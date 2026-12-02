package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildFrameworkClosureGinHandlerKind(t *testing.T) {
	const goFile = "internal/config/gitignore_chain.go"
	goRaw, err := languages.NewGoExtractor().Extract(goFile, []byte(`package config
import "path"
func segmentMatches(pattern, name string) bool {
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}
`))
	require.NoError(t, err)
	var registrar *graph.Node
	for _, n := range goRaw.Nodes {
		if n.Name == "segmentMatches" && n.Kind == graph.KindFunction {
			registrar = n
			break
		}
	}
	require.NotNil(t, registrar)
	// Reproduce the observed nomination from the extractor. Gin reads only
	// the enclosing declaration here, not the raw path.Match call edge.
	require.Contains(t, ginHandlerNames(registrar.Meta["gin_handlers"]), "name")
	dispatcher := closureFrameworkNode("router/dispatch.go", "Next", "go", graph.KindMethod)
	dispatcher.Meta = map[string]any{"gin_dispatcher": true}
	rules := frameworkClosureRulesFor(t, SynthGinMiddleware)

	t.Run("held JSON variable", func(t *testing.T) {
		const jsonFile = "fixture/package.json"
		jsonRaw, err := languages.NewJSONExtractor().Extract(jsonFile, []byte(`{"name":"fixture"}`))
		require.NoError(t, err)
		require.Len(t, jsonRaw.Nodes, 2)
		require.Equal(t, "name", jsonRaw.Nodes[1].Name)
		require.Equal(t, graph.KindVariable, jsonRaw.Nodes[1].Kind)
		facts := []store_pebble.ParseFacts{closureFrameworkFacts(dispatcher), closureFrameworkFacts(registrar),
			rebuildEventFacts(jsonFile, "json", jsonRaw.Nodes, jsonRaw.Edges...)}
		full := crossPassNative(facts, true)
		isolated := crossPassNative(facts, false)
		require.Zero(t, ResolveGinMiddlewareCalls(full))
		require.Zero(t, ResolveGinMiddlewareCalls(isolated))

		snap := sealFrameworkClosure(t, rules, facts...)
		requireFrameworkClosure(t, snap, registrar, "")
	})

	t.Run("held callable", func(t *testing.T) {
		// Native Gin limits the kind and workspace, not the language.
		handler := closureFrameworkNode("legacy/handlers.py", "name", "python", graph.KindFunction)
		facts := []store_pebble.ParseFacts{closureFrameworkFacts(dispatcher), closureFrameworkFacts(registrar), closureFrameworkFacts(handler)}
		full := crossPassNative(facts, true)
		require.Equal(t, 1, ResolveGinMiddlewareCalls(full))
		edges := full.GetOutEdges(dispatcher.ID)
		require.Len(t, edges, 1)
		require.Equal(t, handler.ID, edges[0].To)
		require.Equal(t, dispatcher.FilePath, edges[0].FilePath)
		require.Zero(t, ResolveGinMiddlewareCalls(crossPassNative(facts, false)))

		snap := sealFrameworkClosure(t, rules, facts...)
		requireFrameworkClosure(t, snap, dispatcher, "python")
	})
}
