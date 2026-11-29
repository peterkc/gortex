package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func guardClosureRules() store_pebble.RebuildRelationClosureRules {
	return store_pebble.RebuildRelationClosureRules{
		Node: func(n *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit) error {
			return rebuildRelationGuardNode(emit, n, held)
		},
		Edge: func(e *graph.Edge, source, target *graph.Node, held bool, emit store_pebble.RebuildRelationClosureEmit, _ store_pebble.RebuildRelationClosureSeed) error {
			return rebuildRelationGuardEdge(emit, e, source, target, held)
		},
		Bridge: func(e *graph.Edge, source, target *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
			return rebuildRelationGuardBridge(bridge, e, source, target)
		},
	}
}

func guardClosureNode(repo, file, name, language string, kind graph.NodeKind) *graph.Node {
	n := closureFrameworkNode(file, name, language, kind)
	n.RepoPrefix = repo
	if kind == graph.KindFile {
		n.ID = file
	}
	return n
}

func guardClosureCall(n *graph.Node, name, receiver string) *graph.Edge {
	return &graph.Edge{From: n.ID, To: "unresolved::" + name, FilePath: n.FilePath, Line: 3,
		Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred, Meta: map[string]any{"receiver_type": receiver}}
}

func TestRebuildRelationClosureGuardReceiver(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		heldKind                     graph.NodeKind
		heldRepo, receiver, spelling string
		want                         string
	}{
		{"type", graph.KindType, "r", "Client", "*.Do", "python"},
		{"interface", graph.KindInterface, "r", "Client", "*.Do", "python"},
		{"wrong held kind", graph.KindFunction, "r", "Client", "*.Do", ""},
		{"other receiver", graph.KindType, "r", "Unrelated", "*.Do", ""},
		{"other repo", graph.KindType, "s", "Client", "*.Do", ""},
		{"no receiver", graph.KindType, "r", "", "*.Do", ""},
		{"bare Go call", graph.KindType, "r", "Client", "Do", ""},
		{"no held receiver", graph.KindType, "", "Client", "*.Do", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := guardClosureNode("r", "r/app/call.go", "Use", "go", graph.KindFunction)
			method := guardClosureNode("r", "r/impl/method.go", "Do", "go", graph.KindMethod)
			wrongKind := guardClosureNode("r", "r/impl/function.go", "Do", "go", graph.KindFunction)
			wrongName := guardClosureNode("r", "r/impl/other.go", "Other", "go", graph.KindMethod)
			wrongRepo := guardClosureNode("s", "s/impl/method.go", "Do", "go", graph.KindMethod)
			wrongLanguage := guardClosureNode("r", "r/impl/method.ts", "Do", "typescript", graph.KindMethod)
			held := guardClosureNode(tc.heldRepo, tc.heldRepo+"/client.py", "Client", "python", tc.heldKind)
			if tc.heldRepo == "" {
				held.FilePath, held.ID, held.Name = "r/unrelated.py", "r/unrelated.py::Other", "Other"
				held.RepoPrefix = "r"
			}
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(caller, guardClosureCall(caller, tc.spelling, tc.receiver)),
				closureFrameworkFacts(method), closureFrameworkFacts(wrongKind), closureFrameworkFacts(wrongName),
				closureFrameworkFacts(wrongRepo), closureFrameworkFacts(wrongLanguage), closureFrameworkFacts(held),
			}
			snap := sealFrameworkClosure(t, guardClosureRules(), facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, method, tc.want)
			for _, n := range []*graph.Node{wrongKind, wrongName, wrongRepo, wrongLanguage} {
				requireFrameworkClosure(t, snap, n, "")
			}
		})
	}
}

func TestRebuildRelationClosureGuardBarrel(t *testing.T) {
	for _, tc := range []struct {
		name, deepExtractor, want string
		endpoint                  bool
	}{
		{"held deep reexport", "vue", "vue", false},
		{"selected-only reexports", "typescript", "", false},
		{"held endpoint on selected reexport", "typescript", "vue", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := guardClosureNode("r", "r/app/caller.ts", "Use", "typescript", graph.KindFunction)
			outer := guardClosureNode("r", "r/lib/index.ts", "index", "typescript", graph.KindFile)
			mid := guardClosureNode("r", "r/lib/mid.ts", "mid", "typescript", graph.KindFile)
			deep := guardClosureNode("r", "r/lib/deep.ts", "deep", "typescript", graph.KindFile)
			impl := guardClosureNode("r", "r/impl/target.ts", "foo", "typescript", graph.KindFunction)
			unrelated := guardClosureNode("r", "r/unrelated.vue", "Unrelated", "vue", graph.KindFile)
			otherRepo := guardClosureNode("s", "s/app/caller.ts", "Use", "typescript", graph.KindFunction)
			otherTarget := guardClosureNode("s", "s/impl/target.ts", "foo", "typescript", graph.KindFunction)
			value := guardClosureNode("r", "r/value.ts", "foo", "typescript", graph.KindVariable)
			wrongKind := guardClosureNode("r", "r/wrong/type.ts", "foo", "typescript", graph.KindType)
			wrongLang := guardClosureNode("r", "r/wrong/lang.go", "foo", "go", graph.KindFunction)
			wrongName := guardClosureNode("r", "r/wrong/name.ts", "other", "typescript", graph.KindFunction)
			reexport := func(n *graph.Node, spec string) *graph.Edge {
				return &graph.Edge{From: n.ID, To: "unresolved::import::" + spec, FilePath: n.FilePath, Line: 1, Kind: graph.EdgeReExports}
			}
			deepEdge := reexport(deep, "../impl/target")
			if tc.endpoint {
				deepEdge.To = unrelated.ID
			}
			deepFacts := rebuildEventFacts(deep.FilePath, tc.deepExtractor, []*graph.Node{deep}, deepEdge)
			imp := &graph.Edge{From: caller.ID, To: "unresolved::import::../lib/index", Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 1}
			facts := []store_pebble.ParseFacts{
				closureFrameworkFacts(caller, imp, guardClosureCall(caller, "foo", "")),
				closureFrameworkFacts(outer, reexport(outer, "./mid")),
				closureFrameworkFacts(mid, reexport(mid, "./deep")), deepFacts,
				closureFrameworkFacts(impl), closureFrameworkFacts(value), closureFrameworkFacts(unrelated),
				closureFrameworkFacts(otherRepo, guardClosureCall(otherRepo, "foo", "")), closureFrameworkFacts(otherTarget),
				closureFrameworkFacts(wrongKind), closureFrameworkFacts(wrongLang), closureFrameworkFacts(wrongName),
			}
			snap := sealFrameworkClosure(t, guardClosureRules(), facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, impl, tc.want)
			requireFrameworkClosure(t, snap, value, tc.want)
			for _, n := range []*graph.Node{otherRepo, otherTarget, wrongKind, wrongLang, wrongName} {
				requireFrameworkClosure(t, snap, n, "")
			}
		})
	}
}

func TestRebuildRelationClosureGuardAdmission(t *testing.T) {
	source := guardClosureNode("r", "r/app.ts", "Use", "typescript", graph.KindFunction)
	for _, tc := range []struct {
		name, to, origin string
		kind             graph.EdgeKind
		want             bool
	}{
		{"bare call", "foo", graph.OriginASTInferred, graph.EdgeCalls, true},
		{"member reference", "*.foo", graph.OriginTextMatched, graph.EdgeReferences, true},
		{"promotable member read", "*.foo", graph.OriginTextMatched, graph.EdgeReads, true},
		{"promotable bare read", "foo", graph.OriginTextMatched, graph.EdgeReads, true},
		{"structured read is not promoted here", "import::foo", graph.OriginTextMatched, graph.EdgeReads, false},
		{"default weak origin", "foo", "", graph.EdgeCalls, true},
		{"import target", "import::foo", graph.OriginASTInferred, graph.EdgeCalls, false},
		{"strong origin", "foo", graph.OriginASTResolved, graph.EdgeCalls, false},
		{"not a guard job", "foo", graph.OriginASTInferred, graph.EdgeWrites, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := guardClosureCall(source, tc.to, "")
			e.Origin, e.Kind = tc.origin, tc.kind
			var projected, bridged bool
			require.NoError(t, rebuildRelationGuardEdge(func(kind store_pebble.RebuildRelationClosure, token string) error {
				if kind == store_pebble.RebuildRelationGuardReexport {
					projected = true
				}
				return nil
			}, e, source, nil, false))
			require.NoError(t, rebuildRelationGuardBridge(func(in store_pebble.RebuildRelationClosure, token string, out store_pebble.RebuildRelationClosure, key string) error {
				if in == store_pebble.RebuildRelationGuardReexport {
					bridged = true
				}
				return nil
			}, e, source, nil))
			require.Equal(t, tc.want, projected)
			require.Equal(t, tc.want, bridged)
		})
	}
}

func TestRebuildRelationClosureGuardHeldReexportScope(t *testing.T) {
	for _, tc := range []struct {
		name           string
		source, target *graph.Node
		want           []string
	}{
		{"normal", &graph.Node{RepoPrefix: "r"}, nil, []string{"guard-reexport\x00r"}},
		{"missing source", nil, nil, []string{"guard-reexport\x00"}},
		{"cross repo", &graph.Node{RepoPrefix: "r"}, &graph.Node{RepoPrefix: "s"}, []string{"guard-reexport\x00r"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &graph.Edge{From: "r/lib/index.ts", To: "unresolved::import::./impl", Kind: graph.EdgeReExports}
			var got []string
			require.NoError(t, rebuildRelationGuardEdge(func(kind store_pebble.RebuildRelationClosure, token string) error {
				require.Equal(t, store_pebble.RebuildRelationGuardReexport, kind)
				got = append(got, token)
				return nil
			}, e, tc.source, tc.target, true))
			require.Equal(t, tc.want, got)
		})
	}
}
