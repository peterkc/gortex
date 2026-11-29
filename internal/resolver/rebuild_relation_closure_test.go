package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildRelationClosureNamesAndPathVariants(t *testing.T) {
	keys := make(map[store_pebble.RebuildRelationClosure]map[string]bool)
	emit := func(kind store_pebble.RebuildRelationClosure, key string) error {
		if keys[kind] == nil {
			keys[kind] = make(map[string]bool)
		}
		keys[kind][key] = true
		return nil
	}
	seeded := make(map[string]bool)
	seed := func(kind store_pebble.RebuildRelationClosure, key, language string) error {
		require.Equal(t, store_pebble.RebuildRelationPath, kind)
		require.Equal(t, "json", language)
		seeded[key] = true
		return nil
	}
	rules := RebuildRelationClosureRules(AllFrameworkSynthesizers(), func(file, spec string) (RebuildRelationImportVariants, []string, bool, error) {
		require.Equal(t, "caller.ts", file)
		require.Equal(t, "pkg", spec)
		return RebuildRelationImportVariants{Paths: []string{"first/entry.json", "keep/entry.ts"}}, []string{"json"}, true, nil
	})
	require.NoError(t, rules.Edge(&graph.Edge{From: "caller.ts", To: "unresolved::import::pkg", FilePath: "caller.ts", Kind: graph.EdgeImports}, nil, nil, false, emit, seed))
	for _, key := range []string{"entry\x00pkg", "spec\x00first/entry.json", "spec\x00keep/entry.ts"} {
		require.True(t, seeded[key], key)
	}
	// The raw directory bucket survives the suppressed first alias point:
	// a separately indexed native entry point matches the original spec.
	require.NoError(t, rules.Node(&graph.Node{ID: "lib/pkg/index.ts", FilePath: "lib/pkg/index.ts", Kind: graph.KindFile}, false, emit))
	require.True(t, keys[store_pebble.RebuildRelationPath]["entry\x00pkg"])
	clear(keys)
	require.NoError(t, rules.Edge(&graph.Edge{From: "App.vue::F", To: "unresolved::*.Run", FilePath: "App.vue", Kind: graph.EdgeCalls}, nil, nil, true, emit, seed))
	require.True(t, keys[store_pebble.RebuildRelationName]["main:any:held-site\x00Run"])
	clear(keys)
	require.NoError(t, rules.Edge(&graph.Edge{From: "App.vue::F", To: "unresolved::sqlfn::charge", FilePath: "App.vue", Kind: graph.EdgeCalls}, nil, nil, true, emit, seed))
	require.True(t, keys[store_pebble.RebuildRelationName]["sqlfn:charge"])
	clear(keys)
	require.NoError(t, rules.Node(&graph.Node{ID: "App.vue::login", Name: "login", FilePath: "App.vue", Kind: graph.KindFunction, Language: "vue",
		Meta: map[string]any{"vuex_action": "login", "vuex_namespace": "auth", "vuex_kind": "action"}}, true, emit))
	require.True(t, keys[store_pebble.RebuildRelationPass]["framework-role:vuex"])
	clear(keys)
	require.NoError(t, rules.Edge(&graph.Edge{From: "caller.ts::F", To: "unresolved::*.login", FilePath: "caller.ts", Kind: graph.EdgeCalls,
		Meta: map[string]any{"via": vuexDispatchVia, "vuex_key": "auth/login", "vuex_kind": "action"}}, nil, nil, false, emit, seed))
	require.True(t, keys[store_pebble.RebuildRelationPass]["framework-role:vuex"])
}

func TestRebuildRelationClosureLanguageDirection(t *testing.T) {
	type key struct {
		kind store_pebble.RebuildRelationClosure
		name string
	}
	rules := RebuildRelationClosureRules(AllFrameworkSynthesizers(), nil)
	keysForNode := func(n *graph.Node, held bool) map[key]bool {
		t.Helper()
		keys := make(map[key]bool)
		require.NoError(t, rules.Node(n, held, func(kind store_pebble.RebuildRelationClosure, name string) error {
			if name != "" {
				keys[key{kind, name}] = true
			}
			return nil
		}))
		return keys
	}
	keysForEdge := func(e *graph.Edge, source *graph.Node, held bool) map[key]bool {
		t.Helper()
		keys := make(map[key]bool)
		require.NoError(t, rules.Edge(e, source, nil, held, func(kind store_pebble.RebuildRelationClosure, name string) error {
			if name != "" {
				keys[key{kind, name}] = true
			}
			return nil
		}, nil))
		return keys
	}
	matches := func(a, b map[key]bool) bool {
		for k := range a {
			if b[k] {
				return true
			}
		}
		return false
	}
	goFn := &graph.Node{ID: "sample.go::Frozen", Name: "Frozen", FilePath: "sample.go", Kind: graph.KindFunction, Language: "go", Meta: map[string]any{"visibility": "public"}}
	pyFn := &graph.Node{ID: "test_deferred.py::test_deferred", Name: "test_deferred", FilePath: "test_deferred.py", Kind: graph.KindFunction, Language: "python", Meta: map[string]any{"visibility": "public"}}
	vueType := &graph.Node{ID: "Foo.vue::Foo", Name: "Foo", FilePath: "Foo.vue", Kind: graph.KindType, Language: "vue", Meta: map[string]any{"component": true, "exported": true}}
	goKeys := keysForNode(goFn, false)
	require.False(t, matches(goKeys, keysForNode(pyFn, true)), "visibility is not a native lookup key")
	require.False(t, matches(goKeys, keysForNode(vueType, true)), "a held component is not a Go hierarchy participant")
	goSite := &graph.Edge{Kind: graph.EdgeCalls, To: "unresolved::test_deferred", From: goFn.ID, FilePath: goFn.FilePath}
	require.False(t, matches(keysForEdge(goSite, goFn, false), keysForNode(pyFn, true)), "Go main lookup excludes Python")
	pySite := &graph.Edge{Kind: graph.EdgeCalls, To: "unresolved::Frozen", From: pyFn.ID, FilePath: pyFn.FilePath}
	require.False(t, matches(keysForEdge(pySite, pyFn, true), goKeys), "reverse Python main lookup also excludes Go")
	vueSite := &graph.Edge{Kind: graph.EdgeCalls, To: "unresolved::Frozen", From: vueType.ID, FilePath: vueType.FilePath}
	require.True(t, matches(keysForEdge(vueSite, vueType, true), goKeys), "unclassified Vue sources may reach Go")
	pySite.Meta = map[string]any{"via": "fastapi.Depends"}
	require.True(t, matches(keysForEdge(pySite, pyFn, true), goKeys), "native FastAPI convention lookup has no candidate-language filter")
	// A tagged JS lookup and ordinary held Python declaration share a real
	// framework name, not a global framework-declaration cohort.
	js := &graph.Node{ID: "effect.ts::E", FilePath: "effect.ts", Kind: graph.KindFunction, Language: "typescript"}
	ngrx := &graph.Edge{Kind: graph.EdgeCalls, From: js.ID, To: "unresolved::*.test_deferred", FilePath: js.FilePath, Meta: map[string]any{"via": "ngrx-effect", "ngrx_action": "test_deferred"}}
	require.True(t, matches(keysForEdge(ngrx, js, false), keysForNode(pyFn, true)))
}
