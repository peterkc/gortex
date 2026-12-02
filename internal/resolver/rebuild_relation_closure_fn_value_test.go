package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildFrameworkFnValueClosureCandidateKind(t *testing.T) {
	const goFile = "app/consumer.go"
	goRaw, err := languages.NewGoExtractor().Extract(goFile, []byte(`package sample
type record struct { dependencies []string }
func consume(inputs *record) int { return len(inputs.dependencies) }
`))
	require.NoError(t, err)
	var caller *graph.Node
	for _, n := range goRaw.Nodes {
		if n.Kind == graph.KindFunction && n.Name == "consume" {
			caller = n
		}
	}
	require.NotNil(t, caller)
	var candidates []*graph.Edge
	for _, e := range goRaw.Edges {
		if e.From == caller.ID && graph.IsFnValuePlaceholder(e.To) && rebuildFnValueSite(e).Name == "dependencies" {
			candidates = append(candidates, e)
		}
	}
	require.Len(t, candidates, 1)
	require.True(t, rebuildFnValueSite(candidates[0]).Ungated)

	const jsonFile = "fixture/package.json"
	jsonRaw, err := languages.NewJSONExtractor().Extract(jsonFile, []byte(`{"dependencies":{}}`))
	require.NoError(t, err)
	require.Len(t, jsonRaw.Nodes, 2)
	require.Equal(t, graph.KindVariable, jsonRaw.Nodes[1].Kind)
	require.Equal(t, "dependencies", jsonRaw.Nodes[1].Name)
	selected := rebuildEventFacts(goFile, "go", goRaw.Nodes, goRaw.Edges...)
	variable := rebuildEventFacts(jsonFile, "json", jsonRaw.Nodes, jsonRaw.Edges...)
	rules := frameworkClosureRulesFor(t, SynthFnValue)

	t.Run("config variable cannot change the native callback", func(t *testing.T) {
		facts := []store_pebble.ParseFacts{selected, variable}
		require.Zero(t, ResolveFnValueCallbacks(crossPassNative(facts, true)))
		require.Zero(t, ResolveFnValueCallbacks(crossPassNative(facts, false)))
		snap := sealFrameworkClosure(t, rules, facts...)
		requireFrameworkClosure(t, snap, caller, "")
	})

	t.Run("held callable changes the native callback", func(t *testing.T) {
		callable := closureFrameworkNode("plugin/ref.py", "dependencies", "python", graph.KindFunction)
		facts := []store_pebble.ParseFacts{selected, closureFrameworkFacts(callable)}
		full := crossPassNative(facts, true)
		require.Equal(t, 1, ResolveFnValueCallbacks(full))
		var targets []string
		for _, e := range full.GetOutEdges(caller.ID) {
			if e.Kind == graph.EdgeReferences && e.Meta["via"] == fnValueRegistrationVia {
				targets = append(targets, e.To)
			}
		}
		require.Equal(t, []string{callable.ID}, targets)
		require.Zero(t, ResolveFnValueCallbacks(crossPassNative(facts, false)))
		snap := sealFrameworkClosure(t, rules, facts...)
		requireFrameworkClosure(t, snap, caller, "python")
	})
}
