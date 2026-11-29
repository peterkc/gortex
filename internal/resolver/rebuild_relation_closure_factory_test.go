package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildRelationClosureFactoryChain(t *testing.T) {
	for _, tc := range []struct {
		name, expr, want string
		typed, enabled   bool
		kind             graph.EdgeKind
	}{
		{name: "typed factory", expr: "useStore()", want: "vue", typed: true, enabled: true, kind: graph.EdgeCalls},
		{name: "typed factory through another return", expr: "useStore().next()", want: "vue", typed: true, enabled: true, kind: graph.EdgeReferences},
		{name: "no return type", expr: "useStore()", enabled: true, kind: graph.EdgeCalls},
		{name: "disabled pass", expr: "useStore()", typed: true, kind: graph.EdgeCalls},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passes []string
			if tc.enabled {
				passes = []string{SynthFactoryChain}
			}
			selection, err := NewFrameworkSynthesizerSelection(passes)
			require.NoError(t, err)
			held := closureFrameworkNode("Foo.vue", "useStore", "vue", graph.KindFunction)
			caller := closureFrameworkNode("caller.ts", "f", "typescript", graph.KindFunction)
			store := closureFrameworkNode("store.ts", "run", "typescript", graph.KindMethod)
			next := closureFrameworkNode("store.ts", "next", "typescript", graph.KindMethod)
			builder := closureFrameworkNode("builder.ts", "run", "typescript", graph.KindMethod)
			unrelated := closureFrameworkNode("unrelated.ts", "other", "typescript", graph.KindMethod)
			store.Meta = map[string]any{"receiver": "Store"}
			next.Meta = map[string]any{"receiver": "Store", "return_type": "Builder"}
			builder.Meta = map[string]any{"receiver": "Builder"}
			unrelated.Meta = map[string]any{"receiver": "Unrelated"}
			if tc.typed {
				held.Meta = map[string]any{"return_type": "Store"}
			}
			e := &graph.Edge{From: caller.ID, To: "unresolved::*.run", Kind: tc.kind, FilePath: caller.FilePath, Line: 1,
				Meta: map[string]any{"receiver_expr": tc.expr}}
			snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil), closureFrameworkFacts(held),
				closureFrameworkFacts(caller, e), rebuildEventFacts(store.FilePath, store.Language, []*graph.Node{store, next}),
				closureFrameworkFacts(builder), closureFrameworkFacts(unrelated))
			requireFrameworkClosure(t, snap, store, tc.want)
			if tc.want != "" {
				requireFrameworkClosure(t, snap, caller, tc.want)
				requireFrameworkClosure(t, snap, builder, tc.want)
			}
			requireFrameworkClosure(t, snap, unrelated, "")
		})
	}
}

func TestRebuildRelationClosureFactoryChainHeldDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name, heldName, want string
		kind                 graph.NodeKind
	}{
		{"held chain base", "Store", "vue", graph.KindType},
		{"unrelated held type", "Other", "", graph.KindType},
		{"held terminal competitor", "run", "vue", graph.KindMethod},
		{"unrelated held method", "other", "", graph.KindMethod},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := closureFrameworkNode("held.vue", tc.heldName, "vue", tc.kind)
			caller := closureFrameworkNode("caller.ts", "f", "typescript", graph.KindFunction)
			run := closureFrameworkNode("store.ts", "run", "typescript", graph.KindMethod)
			run.Meta = map[string]any{"receiver": "Store"}
			create := closureFrameworkNode("seed.ts", "create", "typescript", graph.KindMethod)
			create.Meta = map[string]any{"receiver": "Store", "return_type": "Store"}
			seed := []*graph.Node{create}
			if tc.kind == graph.KindMethod {
				held.Meta = map[string]any{"receiver": "Store"}
				seed = append(seed, closureFrameworkNode(create.FilePath, "Store", "typescript", graph.KindType))
			}
			other := closureFrameworkNode("unrelated.ts", "clean", "typescript", graph.KindMethod)
			other.Meta = map[string]any{"receiver": "Unrelated"}
			e := &graph.Edge{From: caller.ID, To: "unresolved::*.run", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 1,
				Meta: map[string]any{"receiver_expr": "Store.create()"}}
			snap := sealFrameworkClosure(t, factoryClosureRules(t), closureFrameworkFacts(held),
				closureFrameworkFacts(caller, e), rebuildEventFacts(create.FilePath, create.Language, seed),
				closureFrameworkFacts(run), closureFrameworkFacts(other))
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, run, tc.want)
			requireFrameworkClosure(t, snap, other, "")
		})
	}
}

func TestRebuildRelationClosureFactoryChainHeldConformance(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		kind       graph.EdgeKind
		unresolved bool
	}{
		{"held implements", "vue", graph.EdgeImplements, false},
		{"held unresolved extends", "vue", graph.EdgeExtends, true},
		{"no held arc", "", "", false},
		{"unrelated held call", "", graph.EdgeCalls, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("caller.ts", "f", "typescript", graph.KindFunction)
			seed := closureFrameworkNode("factory.ts", "make", "typescript", graph.KindFunction)
			seed.Meta = map[string]any{"return_type": "I"}
			iface := closureFrameworkNode(seed.FilePath, "I", "typescript", graph.KindInterface)
			// The native conformance walk requires the arc source's name, not
			// a type kind. This node alone must seed neither closure path.
			adapt := closureFrameworkNode("adapt.vue", "Adapt", "vue", graph.KindVariable)
			next := closureFrameworkNode("next.ts", "next", "typescript", graph.KindMethod)
			next.Meta = map[string]any{"receiver": "Adapt", "return_type": "Final"}
			run := closureFrameworkNode("final/run.ts", "run", "typescript", graph.KindMethod)
			run.Meta = map[string]any{"receiver": "Final"}
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.run", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 1,
				Meta: map[string]any{"receiver_expr": "make().next()"}}
			held := closureFrameworkFacts(adapt)
			if tc.kind != "" {
				to := iface.ID
				if tc.unresolved {
					to = "unresolved::" + iface.Name
				}
				held = closureFrameworkFacts(adapt, &graph.Edge{
					From: adapt.ID, To: to, Kind: tc.kind, FilePath: adapt.FilePath, Line: 1,
				})
			}
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(caller, call),
				rebuildEventFacts(seed.FilePath, seed.Language, []*graph.Node{seed, iface}),
				closureFrameworkFacts(next), closureFrameworkFacts(run), held,
			}
			snap := sealFrameworkClosure(t, factoryClosureRules(t), facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, run, tc.want)

			// In the native graph, main settles the arc before the chain pass.
			// Use an independent edge value to leave the raw fixture unchanged.
			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, nil)
			}
			native.AddEdge(call)
			wantTarget, moves := call.To, 0
			if tc.kind != "" {
				settled := *held.Edges[0]
				settled.To = iface.ID
				native.AddEdge(&settled)
			}
			if tc.want != "" {
				wantTarget, moves = run.ID, 1
			}
			require.Equal(t, moves, ResolveFactoryChains(native))
			out := native.GetOutEdges(caller.ID)
			require.Len(t, out, 1)
			require.Equal(t, wantTarget, out[0].To)
		})
	}
}

func TestRebuildRelationClosureFactoryChainHeldMethodSet(t *testing.T) {
	for _, tc := range []struct {
		name, want            string
		owner, member         graph.NodeKind
		heldIface, emptyIface bool
	}{
		{name: "held member", want: "kotlin", owner: graph.KindType, member: graph.KindMethod},
		{name: "no held method", owner: graph.KindType},
		{name: "held field member", owner: graph.KindType, member: graph.KindField},
		{name: "held non-type owner", owner: graph.KindVariable, member: graph.KindMethod},
		{name: "held interface", want: "kotlin", owner: graph.KindType, member: graph.KindMethod, heldIface: true},
		{name: "empty held interface", owner: graph.KindType, member: graph.KindMethod, heldIface: true, emptyIface: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iface := closureFrameworkNode("iface.ts", "I", "typescript", graph.KindInterface)
			adapt := closureFrameworkNode("adapt.kt", "Adapt", "kotlin", tc.owner)
			if tc.heldIface {
				iface = closureFrameworkNode("iface.kt", "I", "kotlin", graph.KindInterface)
				adapt = closureFrameworkNode("adapt.ts", "Adapt", "typescript", tc.owner)
			}
			if !tc.emptyIface {
				iface.Meta = map[string]any{"methods": []string{"qualify"}}
			}
			owner := closureFrameworkFacts(adapt)
			if tc.member != "" {
				member := closureFrameworkNode(adapt.FilePath, "qualify", adapt.Language, tc.member)
				owner = rebuildEventFacts(adapt.FilePath, adapt.Language, []*graph.Node{adapt, member}, &graph.Edge{
					From: member.ID, To: adapt.ID, Kind: graph.EdgeMemberOf, FilePath: adapt.FilePath, Line: 1,
				})
			}
			seed := closureFrameworkNode("factory.ts", "make", "typescript", graph.KindFunction)
			seed.Meta = map[string]any{"return_type": "I"}
			next := closureFrameworkNode("next.ts", "next", "typescript", graph.KindMethod)
			next.Meta = map[string]any{"receiver": "Adapt", "return_type": "Final"}
			run := closureFrameworkNode("final/run.ts", "run", "typescript", graph.KindMethod)
			run.Meta = map[string]any{"receiver": "Final"}
			caller := closureFrameworkNode("caller.ts", "f", "typescript", graph.KindFunction)
			call := &graph.Edge{From: caller.ID, To: "unresolved::*.run", Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 1,
				Meta: map[string]any{"receiver_expr": "make().next()"}}
			facts := []store_pebble.ParseFacts{owner, closureFrameworkFacts(iface), closureFrameworkFacts(seed),
				closureFrameworkFacts(next), closureFrameworkFacts(run), closureFrameworkFacts(caller, call)}
			snap := sealFrameworkClosure(t, factoryClosureRules(t), facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, run, tc.want)

			// No fixture supplies an Implements edge. Run native inference first.
			native := graph.New()
			for _, f := range facts {
				native.AddBatch(f.Nodes, f.Edges)
			}
			wantTarget, moves := call.To, 0
			if tc.want != "" {
				wantTarget, moves = run.ID, 1
			}
			require.Equal(t, moves, New(native).InferImplements())
			arcs := native.GetOutEdges(adapt.ID)
			require.Len(t, arcs, moves)
			if moves != 0 {
				require.Equal(t, graph.EdgeImplements, arcs[0].Kind)
				require.Equal(t, iface.ID, arcs[0].To)
				require.Equal(t, MetaViaMethodSetInference, arcs[0].Meta["via"])
			}
			require.Equal(t, moves, ResolveFactoryChains(native))
			out := native.GetOutEdges(caller.ID)
			require.Len(t, out, 1)
			require.Equal(t, wantTarget, out[0].To)
		})
	}
}

func factoryClosureRules(t *testing.T) store_pebble.RebuildRelationClosureRules {
	t.Helper()
	selection, err := NewFrameworkSynthesizerSelection([]string{SynthFactoryChain})
	require.NoError(t, err)
	return RebuildRelationClosureRules(selection, nil)
}
