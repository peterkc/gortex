package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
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
			selection := AllFrameworkSynthesizers()
			if !tc.enabled {
				var err error
				selection, err = NewFrameworkSynthesizerSelection(nil)
				require.NoError(t, err)
			}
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
