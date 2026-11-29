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
	rules := RebuildRelationClosureRules(AllFrameworkSynthesizers(), func(file, spec string) ([]string, []string, bool, error) {
		require.Equal(t, "caller.ts", file)
		require.Equal(t, "pkg", spec)
		return []string{"first/entry.json", "keep/entry.ts"}, []string{"json"}, true, nil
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
	require.True(t, keys[store_pebble.RebuildRelationName]["Run"])
	clear(keys)
	require.NoError(t, rules.Edge(&graph.Edge{From: "App.vue::F", To: "unresolved::sqlfn::charge", FilePath: "App.vue", Kind: graph.EdgeCalls}, nil, nil, true, emit, seed))
	require.True(t, keys[store_pebble.RebuildRelationName]["charge"])
	clear(keys)
	require.NoError(t, rules.Node(&graph.Node{ID: "App.vue::login", Name: "login", FilePath: "App.vue", Kind: graph.KindFunction,
		Meta: map[string]any{"vuex_key": "auth/login", "vuex_action": true}}, true, emit))
	require.True(t, keys[store_pebble.RebuildRelationName]["auth/login"])
	require.True(t, keys[store_pebble.RebuildRelationPass]["framework-declaration"])
}
