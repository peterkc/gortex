package store_pebble

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

// These are synthetic proposals at the real checked reducer boundary. In all
// cases only one identical destination payload is installed and published.
func TestRebuildFallbackEdgeWriterSurvival(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    []rebuildfallbackaudit.Tier
		invalid bool
	}{
		{"new marked winner", []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V2}, false},
		{"equal stationary loser", nil, false},
		{"equal first claimant", []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V2}, false},
		{"delete and reuse", nil, true},
		{"unproved equal refresh", nil, true},
		{"unproved same-key add", nil, true},
		{"unproved source-only refresh", nil, true},
		{"sanctioned provenance stamp", []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V2}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var off []row
			for _, on := range []bool{false, true} {
				func() {
					var o *rebuildfallbackaudit.Observer
					if on {
						o = rebuildfallbackaudit.StartExact(nil)
						defer o.Stop()
					}
					ctx := t.Context()
					b, head, base, declared, raw, _, _ := relationsStageFixture(t, FullProfile)
					// This accepted fixture target is deliberately not Raw.
					want := *raw
					want.To, want.Confidence = declared.ID, 0.7
					other := *raw
					other.To = "unresolved::Zed"
					if tc.name == "equal stationary loser" {
						b.AddEdge(&want)
					}
					if tc.name == "equal first claimant" {
						b.AddEdge(&other)
					}
					func() {
						defer rebuildfallbackaudit.BeginEdges()()
						rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "bare_first", raw, &want)
						moves := []graph.EdgeReindex{{Edge: &want, OldTo: raw.To, OldKind: raw.Kind}}
						if tc.name == "equal first claimant" {
							loser := want
							rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V3, "qualified_miss", &other, &loser)
							moves = append(moves, graph.EdgeReindex{Edge: &loser, OldTo: other.To, OldKind: other.Kind})
						}
						require.NoError(t, b.ApplyLinkReindexes(ctx, moves))
					}()
					switch tc.name {
					case "delete and reuse":
						require.Equal(t, 1, b.RemoveEdgesExact([]*graph.Edge{&want}))
						if on {
							require.Zero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&want)))
						}
						b.AddEdge(&want)
					case "unproved equal refresh":
						b.ReindexEdges([]graph.EdgeReindex{{Edge: &want, OldTo: want.To}}) // bulk path commits equal bytes
					case "unproved same-key add":
						b.AddEdge(&want)
					case "unproved source-only refresh":
						oldFrom := want.From
						want.From = declared.ID + "::source"
						b.AddNode(&graph.Node{ID: want.From, Name: "source", Kind: graph.KindFunction, FilePath: want.FilePath})
						b.ReindexEdges([]graph.EdgeReindex{{Edge: &want, OldFrom: oldFrom, OldTo: want.To, OldFilePath: want.FilePath, OldLine: want.Line, RefreshIdentity: true}})
					case "sanctioned provenance stamp":
						require.True(t, b.SetEdgeProvenance(&want, graph.OriginASTInferred))
					}
					tables, err := b.PrepareRelations(ctx, t.TempDir(), base, nil)
					require.NoError(t, err)
					_, err = head.PublishStage(ctx, tables)
					require.NoError(t, err)
					owner := stageRead(t, head)
					require.Equal(t, []*graph.Edge{&want}, owner.AllEdges())
					rows := relationsSavedRows(t, owner)
					if !on {
						off = rows
						return
					}
					require.Equal(t, off, rows)
					marks, ok := finishFallbackEdgeFixture(o)
					require.Equal(t, !tc.invalid, ok)
					if tc.name == "unproved equal refresh" || tc.name == "unproved same-key add" {
						_, d := o.InspectExactRows()
						if tc.name == "unproved equal refresh" {
							// The adapter invalidates V1 before attempting the unproved write.
							require.Equal(t, rebuildfallbackaudit.SiteExplicitInvalidate, d.Site)
							require.Equal(t, rebuildfallbackaudit.WriterObserver, d.Writer)
							require.Equal(t, []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V1}, d.Tiers)
						} else {
							require.Equal(t, rebuildfallbackaudit.SiteUntaggedOverwrite, d.Site)
							require.Equal(t, rebuildfallbackaudit.WriterPending, d.Writer)
							require.Equal(t, []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V2}, d.Tiers)
						}
						require.Equal(t, rebuildfallbackaudit.DeleteOriginNone, d.DeleteOrigin)
						require.Empty(t, d.DeleteWriter)
					}
					if len(tc.want) == 0 {
						require.Empty(t, marks)
						return
					}
					require.Len(t, marks, 1)
					require.Equal(t, tc.want, marks[0].Links)
					publishedKey := outEdgeKey(&want, edgeIdentity(&want))
					require.Equal(t, hex.EncodeToString(publishedKey), marks[0].Key)
					var matches int
					for _, row := range rows {
						if string(row.key) == string(publishedKey) {
							matches++
							require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(row.value)), marks[0].SHA256)
						}
					}
					require.Equal(t, 1, matches)
				}()
			}
		})
	}
	t.Run("csharp_partial_delete", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			exact, marked bool
		}{
			{name: "marked", exact: true, marked: true},
			{name: "unmarked", exact: true},
			{name: "off", marked: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := newBuild(t, FullProfile)
				ctx := t.Context()
				var o *rebuildfallbackaudit.Observer
				if tc.exact {
					o = rebuildfallbackaudit.StartExact(nil)
					defer o.Stop()
				}
				raw := &graph.Edge{From: "fragment", To: "unresolved::Raw", Kind: graph.EdgeCalls, FilePath: "Fragment.cs", Line: 1}
				bound := *raw
				bound.To = "declared"
				b.AddEdge(raw)
				func() {
					defer rebuildfallbackaudit.BeginEdges()()
					if tc.marked {
						rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "bare_first", raw, &bound)
					}
					require.NoError(t, b.ApplyLinkReindexes(ctx, []graph.EdgeReindex{{Edge: &bound, OldTo: raw.To}}))
				}()
				key := pendingEdgeKey(&bound)
				wantInvalid := tc.exact && tc.marked
				require.Equal(t, wantInvalid, rebuildfallbackaudit.SavedLink(key) != 0)
				got, err := b.pendingEdge(key)
				require.NoError(t, err)
				require.Equal(t, &bound, got)

				// A scratch delete with no replacement, as for a suppressed edge.
				p := rebuildCSharpPartial{b: b}
				require.NoError(t, p.put(append(p.key('d'), key...), nil))
				require.NoError(t, b.withWrites(func() error { return p.apply(ctx) }))
				got, err = b.pendingEdge(key)
				require.NoError(t, err)
				require.Nil(t, got)
				if o != nil {
					require.Equal(t, wantInvalid, o.Stop().Invalid[rebuildfallbackaudit.V1])
				}
			})
		}
	})
}

// The common planned-move writer can delete the input before writing the
// accepted successor. Exercise the exact ordered receipt claim, not SetLink.
func TestRebuildFallbackEdgePlannedCallReplacement(t *testing.T) {
	t.Run("EFCoreDeletion", func(t *testing.T) {
		for _, mode := range []string{"off", "unmarked", "marked"} {
			t.Run(mode, func(t *testing.T) {
				b := newBuild(t, FullProfile)
				var o *rebuildfallbackaudit.Observer
				if mode != "off" {
					o = rebuildfallbackaudit.StartExact(nil)
					defer o.Stop()
				}
				raw := &graph.Edge{From: "entity", To: "table::old", Kind: graph.EdgeModelsTable, FilePath: "Models.cs", Line: 1}
				bound := *raw
				bound.To = "table::model"
				b.AddEdge(raw)
				func() {
					defer rebuildfallbackaudit.BeginEdges()()
					if mode == "marked" {
						// Synthetic proposal for a marked model row at this writer.
						rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "bare_first", raw, &bound)
					}
					require.NoError(t, b.ApplyLinkReindexes(t.Context(), []graph.EdgeReindex{{Edge: &bound, OldTo: raw.To}}))
				}()
				key := pendingEdgeKey(&bound)
				require.Equal(t, mode == "marked", rebuildfallbackaudit.SavedLink(key) != 0)
				p := rebuildEFCore{rebuildCallMoves: rebuildCallMoves{b: b, prefix: rebuildEFCorePrefix, rowBytes: rebuildEFCoreBytes, label: "EF Core models"}}
				require.NoError(t, p.put(append(p.key('d'), key...), nil))
				require.NoError(t, b.withWrites(func() error { return p.apply(t.Context()) }))
				got, err := b.pendingEdge(key)
				require.NoError(t, err)
				require.Nil(t, got)
				if o != nil {
					require.Equal(t, mode == "marked", o.Stop().Invalid[rebuildfallbackaudit.V1])
				}
			})
		}
	})
	for _, tc := range []struct {
		name       string
		newLine    bool
		newTarget  bool
		stationary bool
		invalid    bool
	}{
		{name: "same key", invalid: true},
		{name: "same target different key", newLine: true, invalid: true},
		{name: "new target", newTarget: true},
		{name: "stationary destination", newLine: true, stationary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			ctx := t.Context()
			o := rebuildfallbackaudit.StartExact(nil)
			defer o.Stop()
			raw := &graph.Edge{From: "caller", To: "unresolved::Raw", Kind: graph.EdgeCalls, FilePath: "site.go", Line: 2}
			bound := *raw
			bound.To = "declared"
			b.AddEdge(raw)
			func() {
				defer rebuildfallbackaudit.BeginEdges()()
				rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "bare_first", raw, &bound)
				require.NoError(t, b.ApplyLinkReindexes(ctx, []graph.EdgeReindex{{Edge: &bound, OldTo: raw.To}}))
			}()
			old := pendingEdgeKey(&bound)
			require.NotZero(t, rebuildfallbackaudit.SavedLink(old))
			final := bound
			if tc.newLine {
				final.Line++
			}
			if tc.newTarget {
				final.To = "replacement"
			}
			if tc.stationary {
				b.AddEdge(&final)
			}
			// This is the real scratch plan and its exact receipt-order path.
			p := rebuildCallMoves{b: b, prefix: []byte{'g', '!', 'T'}, rowBytes: 16 << 20, label: "fixture"}
			require.NoError(t, p.stage(old, &final))
			// The receipt key and the live planned key deliberately differ.
			receipt := pendingEdgeKey(raw)
			require.NoError(t, p.claim(receipt, old))
			key := append(p.column('r'), receipt...)
			claim, err := p.marked(key)
			require.NoError(t, err)
			require.NoError(t, p.noteReceipt(key, claim, true))
			require.NoError(t, b.withWrites(func() error { return p.apply(ctx, 1) }))
			got, err := b.pendingEdge(pendingEdgeKey(&final))
			require.NoError(t, err)
			require.Equal(t, &final, got)
			if tc.newTarget || tc.newLine {
				got, err = b.pendingEdge(old)
				require.NoError(t, err)
				require.Nil(t, got)
			}
			require.Zero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&final)))
			require.Equal(t, tc.invalid, o.Stop().Invalid[rebuildfallbackaudit.V1])
		})
	}
}

func TestRebuildFallbackEdgeV10IsSupersededByArgOfLift(t *testing.T) {
	const file = "pkg/name#tag.go"
	var off []row
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("exact=%t", on), func(t *testing.T) {
			var o *rebuildfallbackaudit.Observer
			if on {
				o = rebuildfallbackaudit.StartExact(nil)
				defer o.Stop()
			}
			ctx := t.Context()
			b, head, base, _, _, _, _ := relationsStageFixtureFile(t, FullProfile, 0, file, "go")
			caller := &graph.Node{ID: file + "::Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: file}
			// Known wrong accepted binding: a local under Other is not in
			// Caller's lexical scope. The first '#' merges the two owners.
			local := &graph.Node{ID: file + "::Other#local:x@+2", Name: "x", Kind: graph.KindLocal, FilePath: file, StartLine: 3}
			param := &graph.Node{ID: local.ID + "#param:arg", Name: "arg", Kind: graph.KindParam, FilePath: file, Meta: map[string]any{"position": int64(0)}}
			arg := &graph.Edge{From: caller.ID, To: "unresolved::x", Kind: graph.EdgeArgOf, FilePath: file, Line: 5, Meta: map[string]any{"arg_position": int64(0)}}
			slot := &graph.Edge{From: param.ID, To: local.ID, Kind: graph.EdgeParamOf, FilePath: file, Line: 3}
			b.AddBatch([]*graph.Node{caller, local, param}, []*graph.Edge{arg, slot})
			count, err := b.RebuildBareNameScope(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			bound := *arg
			bound.To = local.ID
			saved, err := b.pendingEdge(pendingEdgeKey(&bound))
			require.NoError(t, err)
			require.Equal(t, &bound, saved)
			if on {
				require.NotZero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&bound)))
			}
			position := func(meta map[string]any, name string) (int, bool) {
				n, ok := meta[name].(int64)
				return int(n), ok
			}
			receipts := func(yield func(ParseFacts, error) bool) {
				yield(ParseFacts{File: graph.FileMetaRow{FilePath: file}, EffectiveLanguage: "go",
					Nodes: []*graph.Node{param}, Edges: []*graph.Edge{arg, slot}}, nil)
			}
			require.NoError(t, b.RebuildArgOf(ctx, receipts, func(e *graph.Edge) (string, int, bool) {
				pos, ok := position(e.Meta, "arg_position")
				return e.To, pos, ok && !strings.Contains(e.To, "#param:") && !graph.IsUnresolvedTarget(e.To)
			}, position))
			lifted := bound
			lifted.To = param.ID
			saved, err = b.pendingEdge(pendingEdgeKey(&lifted))
			require.NoError(t, err)
			require.Equal(t, &lifted, saved)
			if on {
				require.Zero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&bound)))
				require.Zero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&lifted)))
			}
			tables, err := b.PrepareRelations(ctx, t.TempDir(), base, nil)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, tables)
			require.NoError(t, err)
			rows := relationsSavedRows(t, stageRead(t, head))
			if !on {
				off = rows
				return
			}
			require.Equal(t, off, rows)
			marks, ok := finishFallbackEdgeFixture(o)
			require.True(t, ok)
			require.Empty(t, marks)
		})
	}
}

func finishFallbackEdgeFixture(o *rebuildfallbackaudit.Observer) ([]rebuildfallbackaudit.PublishedRow, bool) {
	// Only completion is simulated: selection uses the real Relations seal.
	for _, tier := range []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V1, rebuildfallbackaudit.V2,
		rebuildfallbackaudit.V3, rebuildfallbackaudit.V4, rebuildfallbackaudit.V5, rebuildfallbackaudit.V6,
		rebuildfallbackaudit.V7, rebuildfallbackaudit.V8, rebuildfallbackaudit.V10} {
		rebuildfallbackaudit.Complete(tier)
	}
	rebuildfallbackaudit.Finish()
	return o.ExactRows()
}

// Exercise the sanctioned source writers, not the generic RefreshIdentity API.
// A marked dataflow target survives a source move only if that row wins.
func TestRebuildFallbackEdgeSourceCarry(t *testing.T) {
	for _, writer := range []string{"placeholder", "guard"} {
		for _, stationary := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stationary=%t", writer, stationary), func(t *testing.T) {
				var off map[string][]byte
				for _, on := range []bool{false, true} {
					func() {
						var o *rebuildfallbackaudit.Observer
						if on {
							o = rebuildfallbackaudit.StartExact(nil)
							defer o.Stop()
						}
						b := newBuild(t, FullProfile)
						ctx := t.Context()
						raw := &graph.Edge{From: "unresolved::X", To: "unresolved::arg", Kind: graph.EdgeArgOf, FilePath: "site.go", Line: 5}
						from := "resolved"
						to := "unresolved::X"
						if writer == "placeholder" {
							from, to = to, from
						}
						raw.From = from
						bound := *raw
						bound.To = "local"
						final := bound
						final.From = to
						call := &graph.Edge{From: "caller", To: from, Kind: graph.EdgeCalls, FilePath: raw.FilePath, Line: raw.Line}
						b.AddBatch(nil, []*graph.Edge{raw, call})
						if stationary {
							// A stationary byte-identical row has no mark of its own.
							b.AddEdge(&final)
						}
						func() {
							defer rebuildfallbackaudit.BeginEdges()()
							rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V10, "bare_scope.latest_local", raw, &bound)
							require.NoError(t, b.ApplyLinkReindexes(ctx, []graph.EdgeReindex{{Edge: &bound, OldTo: raw.To}}))
						}()
						tags := rebuildfallbackaudit.SavedLink(pendingEdgeKey(&bound))
						if on {
							require.NotZero(t, tags)
						}
						moved := *call
						moved.To = to
						reindex := graph.EdgeReindex{Edge: &moved, OldTo: call.To}
						if writer == "placeholder" {
							p, err := b.CapturePlaceholderSources(ctx, 1<<20)
							require.NoError(t, err)
							defer func() { require.NoError(t, p.Close()) }()
							require.NoError(t, b.ApplyLinkReindexes(ctx, []graph.EdgeReindex{reindex}))
							require.NoError(t, p.Record(ctx, []graph.EdgeReindex{reindex}))
							stats, err := p.Apply(ctx)
							require.NoError(t, err)
							require.Equal(t, 1, stats.Reindexes)
							require.NoError(t, p.Close())
						} else {
							count, err := b.ApplyRebuildGuardPage(ctx, []graph.EdgeReindex{reindex}, []graph.PlaceholderRepoint{{OldFrom: from, NewFrom: to, FilePath: raw.FilePath, Line: raw.Line}})
							require.NoError(t, err)
							require.Equal(t, 1, count)
						}
						got, err := b.pendingEdge(pendingEdgeKey(&final))
						require.NoError(t, err)
						require.Equal(t, &final, got)
						got, err = b.pendingEdge(pendingEdgeKey(&bound))
						require.NoError(t, err)
						require.Nil(t, got)
						rows := rebuildFrameworkCustodyRows(t, b)
						if !on {
							off = rows
							return
						}
						require.Equal(t, off, rows)
						require.Zero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&bound)))
						if stationary {
							require.Zero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&final)))
						} else {
							require.Equal(t, tags, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&final)))
						}
						require.Empty(t, o.Stop().Invalid)
					}()
				}
			})
		}
	}
}

func TestRebuildFallbackEdgeGuardTargetRevert(t *testing.T) {
	b := newBuild(t, FullProfile)
	o := rebuildfallbackaudit.StartExact(nil)
	defer o.Stop()
	raw := &graph.Edge{From: "caller", To: "unresolved::X", Kind: graph.EdgeCalls, FilePath: "site.go", Line: 5}
	bound := *raw
	bound.To = "resolved"
	b.AddEdge(raw)
	func() {
		defer rebuildfallbackaudit.BeginEdges()()
		rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "first_callable", raw, &bound)
		require.NoError(t, b.ApplyLinkReindexes(t.Context(), []graph.EdgeReindex{{Edge: &bound, OldTo: raw.To}}))
	}()
	require.NotZero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&bound)))
	_, err := b.ApplyRebuildGuardPage(t.Context(), []graph.EdgeReindex{{Edge: raw, OldTo: bound.To}}, nil)
	require.NoError(t, err)
	got, err := b.pendingEdge(pendingEdgeKey(raw))
	require.NoError(t, err)
	require.Equal(t, raw, got)
	require.Zero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(raw)))
	require.Zero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&bound)))
	marks, ok := finishFallbackEdgeFixture(o)
	require.True(t, ok)
	require.Empty(t, marks)
}

func TestRebuildFallbackTieByteLimit(t *testing.T) {
	const limit = 4 << 20
	for _, on := range []bool{false, true} {
		func() {
			var used int
			var o *rebuildfallbackaudit.Observer
			if on {
				o = rebuildfallbackaudit.StartExact(nil)
				defer o.Stop()
			}
			// The first key fills the budget; a second key must not be recorded.
			require.True(t, keepFallbackTie(&used, strings.Repeat("a", limit-96)))
			if !on {
				require.Zero(t, used)
				require.True(t, keepFallbackTie(&used, "b"))
				return
			}
			require.Equal(t, limit, used)
			require.False(t, keepFallbackTie(&used, "b"))
			require.Equal(t, limit, used)
			marks, ok := finishFallbackEdgeFixture(o)
			require.False(t, ok)
			require.Empty(t, marks)
			require.True(t, o.Stop().Invalid[rebuildfallbackaudit.V8])
		}()
	}
}

// The existing guard reducer may delete a row named by an aliased move, but
// the alias did not supply that row as a real policy-revert predecessor.
func TestRebuildFallbackGuardDeleteOrigins(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin rebuildfallbackaudit.DeleteOrigin
		writer rebuildfallbackaudit.Writer
	}{
		{"same writer", rebuildfallbackaudit.DeleteOriginPolicyRevert, rebuildfallbackaudit.WriterPending},
		{"later alias", rebuildfallbackaudit.DeleteOriginReindex, rebuildfallbackaudit.WriterFnValue},
		{"source reindex", rebuildfallbackaudit.DeleteOriginSourceReindex, rebuildfallbackaudit.WriterFnValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			o := rebuildfallbackaudit.StartExact(nil)
			defer o.Stop()
			ctx := t.Context()
			raw := graph.Edge{From: "caller", To: "unresolved::X", Kind: graph.EdgeCalls, FilePath: "site.go", Line: 5}
			if tc.name == "source reindex" {
				raw.Kind = graph.EdgeArgOf
			}
			bound := raw
			bound.To = "resolved"
			b.AddEdge(&raw)
			func() {
				defer rebuildfallbackaudit.BeginEdges()()
				rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "first_callable", &raw, &bound)
				require.NoError(t, b.ApplyLinkReindexes(ctx, []graph.EdgeReindex{{Edge: &bound, OldTo: raw.To}}))
			}()
			key := pendingEdgeKey(&bound)
			require.NotZero(t, rebuildfallbackaudit.SavedLink(key))
			switch tc.name {
			case "same writer":
				_, err := b.ApplyRebuildGuardPage(ctx, []graph.EdgeReindex{{Edge: &raw, OldTo: bound.To}}, nil)
				require.NoError(t, err)
			case "later alias":
				prior := bound
				prior.To = "prior"
				b.AddEdge(&prior)
				moves := []graph.EdgeReindex{{Edge: &raw, OldTo: prior.To}, {Edge: &raw, OldTo: bound.To}}
				_, err := b.ApplyRebuildGuardPage(ctx, moves, nil)
				require.NoError(t, err)
			case "source reindex":
				call := graph.Edge{From: "invoke", To: bound.From, Kind: graph.EdgeCalls, FilePath: bound.FilePath, Line: bound.Line}
				b.AddEdge(&call)
				revert := call
				revert.To = "unresolved::caller"
				count, err := b.ApplyRebuildGuardPage(ctx, []graph.EdgeReindex{{Edge: &revert, OldTo: call.To}},
					[]graph.PlaceholderRepoint{{OldFrom: call.To, NewFrom: revert.To, FilePath: call.FilePath, Line: call.Line}})
				require.NoError(t, err)
				require.Equal(t, 1, count)
				moved := bound
				moved.From = revert.To
				require.NotZero(t, rebuildfallbackaudit.SavedLink(pendingEdgeKey(&moved)))
			}
			got, err := b.pendingEdge(key)
			require.NoError(t, err)
			require.Nil(t, got)
			require.Zero(t, rebuildfallbackaudit.SavedLink(key))
			require.NoError(t, b.addEdgeWithCustody(&bound, rebuildEdgeCustody{}, tc.writer))
			_, d := o.InspectExactRows()
			require.Equal(t, rebuildfallbackaudit.SiteUntaggedOverwrite, d.Site)
			require.Equal(t, tc.writer, d.Writer)
			require.Equal(t, tc.origin, d.DeleteOrigin)
			require.Equal(t, rebuildfallbackaudit.WriterPending, d.DeleteWriter)
			require.Equal(t, []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V2}, d.Tiers)
			require.Zero(t, d.V2ReassertedByWriter[tc.writer])
		})
	}
}
