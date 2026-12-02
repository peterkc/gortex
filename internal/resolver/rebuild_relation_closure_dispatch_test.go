package resolver

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildFrameworkClosureUnqueriedDispatchName(t *testing.T) {
	for _, pass := range []string{SynthNgRxEffect, SynthStoreFactory} {
		t.Run(pass, func(t *testing.T) {
			held := closureFrameworkNode("package.json", "name", "json", graph.KindVariable)
			live := closureFrameworkNode("product.go", "name", "go", graph.KindVariable)
			snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, pass), closureFrameworkFacts(held), closureFrameworkFacts(live))
			requireFrameworkClosure(t, snap, live, "")
		})
	}
}

func TestRebuildFrameworkClosureDispatchElection(t *testing.T) {
	for _, pass := range []string{SynthNgRxEffect, SynthStoreFactory} {
		t.Run(pass, func(t *testing.T) {
			held := closureFrameworkNode(".gortex.yaml", "query", "yaml", graph.KindVariable)
			live := closureFrameworkNode("state/action.ts", "query", "typescript", graph.KindVariable)
			caller := closureFrameworkNode("site/dispatch.ts", "Dispatch", "typescript", graph.KindFunction)
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.query", Kind: graph.EdgeCalls, FilePath: caller.FilePath}
			nodes := []*graph.Node{caller, live}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(held), closureFrameworkFacts(live)}
			resolve := ResolveNgRxEffects
			if pass == SynthNgRxEffect {
				call.Meta = map[string]any{"via": ngrxEffectVia, "ngrx_action": "query"}
			} else {
				resolve = ResolveStoreFactoryCalls
				live.Kind = graph.KindFunction
				call.Meta = map[string]any{"via": storeFactoryVia, "store_binding": "query", "store_action": "query"}
				live.Meta = map[string]any{"store_factory": "query", "store_member": "query"}
				getter := closureFrameworkNode(live.FilePath, "query", "typescript", graph.KindVariable)
				getter.ID += ":getter"
				other := closureFrameworkNode("state/other.ts", "query", "typescript", graph.KindFunction)
				other.Meta = live.Meta
				nodes = append(nodes, getter, other)
				facts[1] = rebuildEventFacts(live.FilePath, live.Language, []*graph.Node{live, getter})
				facts = append(facts, closureFrameworkFacts(other))
			}
			for _, keepHeld := range []bool{true, false} {
				g := graph.New()
				for _, node := range nodes {
					g.AddNode(node)
				}
				want := live.ID
				if keepHeld {
					g.AddNode(held)
					want = call.To
				}
				edge := *call
				edge.Meta = maps.Clone(call.Meta)
				g.AddEdge(&edge)
				resolve(g)
				out := g.GetOutEdges(caller.ID)
				require.Len(t, out, 1)
				require.Equal(t, want, out[0].To, "include held variable: %t", keepHeld)
			}
			facts = append(facts, closureFrameworkFacts(caller, call))
			snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, pass), facts...)
			requireFrameworkClosure(t, snap, caller, "yaml")
			requireFrameworkClosure(t, snap, live, "yaml")
		})
	}
}
