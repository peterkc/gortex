package store_pebble

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildFnValueExternalProducerProof(t *testing.T) {
	for _, name := range []string{"produced", "pre-existing", "stale", "unmarked", "conflicting receipt", "malformed stamp"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			b := newBuild(t, FullProfile)
			const file = "site.go"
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
			if name == "pre-existing" {
				b.AddNode(symbol)
			}
			desired := func(e *graph.Edge) (*graph.Node, *graph.Node, error) {
				if graph.EdgeIdentityFor(e) == graph.EdgeIdentityFor(call) {
					return module, symbol, nil
				}
				return nil, nil, nil
			}
			require.NoError(t, b.RebuildGoExternalCalls(ctx, desired, func(any) int { return 0 }))
			live := pendingNodeKey(symbol.ID)
			stamp := rebuildGoExternalSymbolStampKey(live)
			if name == "stale" {
				changed := *symbol
				changed.Meta = map[string]any{"external": true, "module_path": "time", "module_role": "stdlib", "changed": true}
				b.AddNode(&changed) // The lookup fields agree; the full producer digest does not.
			}
			if name == "unmarked" {
				require.NoError(t, b.pending.Delete(stamp, pebble.NoSync))
			}
			if name == "conflicting receipt" {
				raw := *symbol
				raw.FilePath = file
				facts.Nodes = append(facts.Nodes, &raw)
				facts.File.NodeCount++
			}
			if name == "malformed stamp" {
				require.NoError(t, b.pending.Set(stamp, []byte{1}, pebble.NoSync))
			}
			// Fix the lookup program to a single global name. The resolver tests
			// separately exercise the native selector and registration payload.
			want := &graph.Edge{From: caller.ID, To: symbol.ID, Kind: graph.EdgeReferences, FilePath: file, Line: 2,
				Confidence: 0.45, Origin: graph.OriginASTInferred}
			rules := RebuildFnValueRules{
				Site: func(e *graph.Edge) RebuildFnValueSite {
					if e != nil && graph.IsFnValuePlaceholder(e.To) {
						return RebuildFnValueSite{Name: symbol.Name}
					}
					return RebuildFnValueSite{}
				},
				Prototype:    func(*graph.Node) bool { return false },
				LocalLinkage: func(*graph.Node) bool { return false },
				Registration: func(e *graph.Edge, _, id string, conf float64, origin string, _ int) *graph.Edge {
					return &graph.Edge{From: e.From, To: id, Kind: graph.EdgeReferences, FilePath: e.FilePath, Line: e.Line,
						Confidence: conf, Origin: origin}
				},
				Choose: func(_ string, _, _ bool, lookups graph.FnValueLookups) (float64, string, int) {
					return 0.45, graph.OriginASTInferred, lookups.Global()
				},
			}
			receipts := func(yield func(ParseFacts, error) bool) { yield(facts, nil) }
			before := rebuildFrameworkCustodyRows(t, b)
			count, err := b.RebuildFnValueCallbacks(ctx, receipts, rules)
			if name != "produced" {
				require.ErrorIs(t, err, ErrRebuildFnValue)
				if name == "malformed stamp" {
					require.ErrorIs(t, err, errInvalidRecord)
					require.ErrorContains(t, err, "go external symbol producer stamp")
				} else {
					var refused *RebuildUnknownProvenanceError
					require.ErrorAs(t, err, &refused)
					require.Equal(t, &RebuildUnknownProvenanceError{Count: 1, First: graph.EdgeIdentityFor(site)}, refused)
				}
				require.Zero(t, count)
				require.Equal(t, before, rebuildFrameworkCustodyRows(t, b))
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, 1, count)
			stored, err := b.pendingEdge(pendingEdgeKey(want))
			require.NoError(t, err)
			require.Equal(t, want, stored)
			stored, err = b.pendingEdge(pendingEdgeKey(site))
			require.NoError(t, err)
			require.Equal(t, site, stored)
			requireRebuildLinkCustody(t, b, want, rebuildEdgeCustody{proof: rebuildProofFnValueCallback})
			_, err = rebuildReceiptKey(b.pending, pendingEdgeKey(want))
			require.ErrorIs(t, err, ErrRebuildUnknownProvenance)
			after := rebuildFrameworkCustodyRows(t, b)
			require.Equal(t, before[string(stamp)], after[string(stamp)])
			count, err = b.RebuildFnValueCallbacks(ctx, receipts, rules)
			require.NoError(t, err)
			require.Zero(t, count)
			require.Equal(t, after, rebuildFrameworkCustodyRows(t, b))
		})
	}
}

// Cancel just after the empty visit's final context read, but before it returns
// to recordNodes. The read itself still returns the value it observed.
type fnValueExitCancelContext struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *fnValueExitCancelContext) Err() error {
	err := c.Context.Err()
	c.checks++
	if c.checks == 3 {
		c.cancel()
	}
	return err
}

func TestRebuildFnValueRecordNodesEmptyStampCancellation(t *testing.T) {
	b := newBuild(t, FullProfile)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// With no receipts or stamps, the three reads are the view entry,
	// pendingVisit exit and view read exit. Cancel after the last one.
	late := &fnValueExitCancelContext{Context: ctx, cancel: cancel}
	pass := rebuildFnValuePass{rebuildCallMoves: rebuildCallMoves{b: b}}
	receipts := func(func(ParseFacts, error) bool) {}
	err := pass.recordNodes(late, receipts)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.ErrorIs(t, err, context.Canceled)
}
