package store_pebble

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

// The producer fixture follows TestRebuildFnValueExternalProducerProof: an
// exact Go external producer stamp supplies a callable absent from receipts.
// Only the V2 chooser and the guard verdict are supplied as test inputs.
func TestRebuildFallbackGuardFnValueReassertion(t *testing.T) {
	for _, name := range []string{"policy_revert", "explicit_delete", "guard_keeps_occupied_key"} {
		t.Run(name, func(t *testing.T) {
			run := func(o *rebuildfallbackaudit.Observer) []row {
				ctx := t.Context()
				b, head, base, _, _, manifest, _ := relationsStageFixture(t, FullProfile)
				file := manifest.Path
				caller := &graph.Node{ID: file + "::register", Name: "register", FilePath: file, Kind: graph.KindFunction, Language: "go"}
				module := &graph.Node{ID: "module::go:time", Name: "time", Kind: graph.KindModule, Language: "go"}
				symbol := &graph.Node{ID: "stdlib::time::After", Name: "After", Kind: graph.KindFunction, Language: "go",
					Meta: map[string]any{"external": true, "module_path": "time", "module_role": "stdlib"}}
				call := &graph.Edge{From: caller.ID, To: symbol.ID, Kind: graph.EdgeCalls, FilePath: file, Line: 1}
				site := &graph.Edge{From: caller.ID, To: graph.FnValuePlaceholderMarker + symbol.Name, Kind: graph.EdgeReferences,
					FilePath: file, Line: 2, Origin: graph.OriginSpeculative}
				facts := ParseFacts{EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: file, NodeCount: 1},
					Nodes: []*graph.Node{caller}, Edges: []*graph.Edge{call, site}}
				b.AddBatch(facts.Nodes, facts.Edges)
				desired := func(e *graph.Edge) (*graph.Node, *graph.Node, error) {
					if graph.EdgeIdentityFor(e) == graph.EdgeIdentityFor(call) {
						return module, symbol, nil
					}
					return nil, nil, nil
				}
				require.NoError(t, b.RebuildGoExternalCalls(ctx, desired, func(any) int { return 0 }))

				out := &graph.Edge{From: caller.ID, To: symbol.ID, Kind: graph.EdgeReferences, FilePath: file, Line: site.Line,
					Confidence: 0.45, Origin: graph.OriginASTInferred}
				raw := *site
				raw.To = "unresolved::guard_target"
				bound := *out
				bound.Confidence = 0.7 // Distinguish the old V2 row from the new writer's bytes.
				b.AddEdge(&raw)
				func() {
					defer rebuildfallbackaudit.BeginEdges()()
					rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "first_callable", &raw, &bound)
					require.NoError(t, b.ApplyLinkReindexes(ctx, []graph.EdgeReindex{{Edge: &bound, OldTo: raw.To}}))
				}()
				key := pendingEdgeKey(out)
				if o != nil {
					require.NotZero(t, rebuildfallbackaudit.SavedLink(key))
				}
				want := out
				var wrote uint64 = 1
				switch name {
				case "policy_revert":
					revert := bound
					revert.To, revert.Confidence = raw.To, 0
					revert.Meta = map[string]any{"guard_reverted": true}
					_, err := b.ApplyRebuildGuardPage(ctx, []graph.EdgeReindex{{Edge: &revert, OldTo: bound.To}}, nil)
					require.NoError(t, err)
					stored, err := b.pendingEdge(pendingEdgeKey(&revert))
					require.NoError(t, err)
					require.Equal(t, &revert, stored)
				case "explicit_delete":
					require.Equal(t, 1, b.RemoveEdgesExact([]*graph.Edge{&bound}))
				case "guard_keeps_occupied_key":
					// The other row reverts into the already occupied key. The
					// guard clears the winner's Origin but must not delete it.
					other := bound
					other.To = "unresolved::other_bound"
					b.AddEdge(&other)
					revert := other
					revert.To, revert.Confidence = bound.To, 0
					_, err := b.ApplyRebuildGuardPage(ctx, []graph.EdgeReindex{{Edge: &revert, OldTo: other.To}}, nil)
					require.NoError(t, err)
					winner := bound
					winner.Origin = ""
					want, wrote = &winner, 0
				}
				stored, err := b.pendingEdge(key)
				require.NoError(t, err)
				if wrote != 0 {
					require.Nil(t, stored)
					require.Zero(t, rebuildfallbackaudit.SavedLink(key))
				} else {
					require.Equal(t, want, stored)
					if o != nil {
						require.NotZero(t, rebuildfallbackaudit.SavedLink(key))
					}
				}

				rules := RebuildFnValueRules{
					Site: func(e *graph.Edge) RebuildFnValueSite {
						if e != nil && graph.IsFnValuePlaceholder(e.To) {
							return RebuildFnValueSite{Name: symbol.Name}
						}
						return RebuildFnValueSite{}
					},
					Prototype:    func(*graph.Node) bool { return false },
					LocalLinkage: func(*graph.Node) bool { return false },
					Registration: func(e *graph.Edge, _, target string, conf float64, origin string, _ int) *graph.Edge {
						return &graph.Edge{From: e.From, To: target, Kind: graph.EdgeReferences, FilePath: e.FilePath, Line: e.Line,
							Confidence: conf, Origin: origin}
					},
					Choose: func(_ string, _, _ bool, lookups graph.FnValueLookups) (float64, string, int) {
						return 0.45, graph.OriginASTInferred, lookups.Global()
					},
				}
				receipts := func(yield func(ParseFacts, error) bool) { yield(facts, nil) }
				count, err := b.RebuildFnValueCallbacks(ctx, receipts, rules)
				require.NoError(t, err)
				require.Equal(t, wrote, count)
				stored, err = b.pendingEdge(key)
				require.NoError(t, err)
				require.Equal(t, want, stored)
				if wrote != 0 {
					requireRebuildLinkCustody(t, b, out, rebuildEdgeCustody{proof: rebuildProofFnValueCallback})
					require.Zero(t, rebuildfallbackaudit.SavedLink(key))
				}
				stored, err = b.pendingEdge(pendingEdgeKey(site))
				require.NoError(t, err)
				require.Equal(t, site, stored)
				count, err = b.RebuildFnValueCallbacks(ctx, receipts, rules)
				require.NoError(t, err)
				require.Zero(t, count, "a repeat turn must not rewrite the occupied key")

				tables, err := b.PrepareRelations(ctx, t.TempDir(), base, nil)
				require.NoError(t, err)
				_, err = head.PublishStage(ctx, tables)
				require.NoError(t, err)
				owner := stageRead(t, head)
				var matching []*graph.Edge
				for _, e := range owner.AllEdges() {
					if graph.EdgeIdentityFor(e) == graph.EdgeIdentityFor(out) {
						matching = append(matching, e)
					}
				}
				require.Equal(t, []*graph.Edge{want}, matching)
				if o != nil {
					assertFnValueRetirement(t, o, name, matching[0], wrote)
				}
				return relationsSavedRows(t, owner)
			}

			require.False(t, rebuildfallbackaudit.Enabled())
			off := run(nil)
			o := rebuildfallbackaudit.StartExact(nil)
			defer o.Stop()
			require.Equal(t, off, run(o), "all owner-opened Product key/value bytes")
		})
	}
}

func assertFnValueRetirement(t *testing.T, o *rebuildfallbackaudit.Observer, name string, published *graph.Edge, wrote uint64) {
	t.Helper()
	marks, ok := finishFallbackEdgeFixture(o)
	_, d := o.InspectExactRows()
	require.Equal(t, wrote, d.EvaluatedWritesByWriter[rebuildfallbackaudit.WriterFnValue])
	require.Equal(t, wrote, d.CheckedWritesByWriter[rebuildfallbackaudit.WriterFnValue])
	require.Zero(t, d.AfterLatchWritesByWriter[rebuildfallbackaudit.WriterFnValue])
	switch name {
	case "policy_revert":
		require.True(t, ok, "%+v", d)
		require.Empty(t, marks)
		require.EqualValues(t, 1, d.V2ReassertedByWriter[rebuildfallbackaudit.WriterFnValue])
		for writer, count := range d.V2ReassertedByWriter {
			if writer != rebuildfallbackaudit.WriterFnValue {
				require.Zero(t, count, writer)
			}
		}
	case "explicit_delete":
		require.False(t, ok)
		require.Empty(t, marks)
		require.Equal(t, rebuildfallbackaudit.SiteUntaggedOverwrite, d.Site)
		require.Equal(t, rebuildfallbackaudit.WriterFnValue, d.Writer)
		require.Equal(t, rebuildfallbackaudit.DeleteOriginExplicit, d.DeleteOrigin)
		require.Equal(t, rebuildfallbackaudit.WriterPending, d.DeleteWriter)
		require.Equal(t, []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V2}, d.Tiers)
		require.Zero(t, d.V2ReassertedByWriter[rebuildfallbackaudit.WriterFnValue])
	case "guard_keeps_occupied_key":
		require.True(t, ok, "%+v", d)
		require.Len(t, marks, 1)
		require.Equal(t, hex.EncodeToString(outEdgeKey(published, edgeIdentity(published))), marks[0].Key)
		require.Equal(t, []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V2}, marks[0].Links)
		require.Zero(t, d.V2ReassertedByWriter[rebuildfallbackaudit.WriterFnValue])
	}
}
