package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildRelationClosureConventionUnqueriedConfigName(t *testing.T) {
	const goFile = "caller.go"
	goRaw, err := languages.NewGoExtractor().Extract(goFile, []byte(`package sample
import "encoding/json"
func name() { _, _ = json.Marshal("sample") }
`))
	require.NoError(t, err)
	const jsonFile = "fixture/package.json"
	jsonRaw, err := languages.NewJSONExtractor().Extract(jsonFile, []byte(`{"name":"fixture"}`))
	require.NoError(t, err)
	var caller *graph.Node
	for _, n := range goRaw.Nodes {
		if n.Kind == graph.KindFunction && n.Name == "name" {
			caller = n
		}
	}
	require.NotNil(t, caller)
	require.Len(t, jsonRaw.Nodes, 2)
	require.Equal(t, "name", jsonRaw.Nodes[1].Name)
	facts := []store_pebble.ParseFacts{
		rebuildEventFacts(goFile, "go", goRaw.Nodes, goRaw.Edges...),
		rebuildEventFacts(jsonFile, "json", jsonRaw.Nodes, jsonRaw.Edges...),
	}
	rules := RebuildRelationClosureRules(crossPassSelection(t, SynthExpressResolve, SynthReactResolve), nil)
	snap := sealFrameworkClosure(t, rules, facts...)
	requireFrameworkClosure(t, snap, caller, "")
	require.NoError(t, snap.RequireRelationCoverageContext(t.Context(), []string{"go", "javascript", "typescript"}, nil))
	var unavailable *store_pebble.ErrLinksNotAvailable
	require.ErrorAs(t, snap.RequireRelationCoverageContext(t.Context(), nil, nil), &unavailable)
	require.Equal(t, []string{"json"}, unavailable.Languages)
	require.Empty(t, unavailable.Affected)
}

func TestRebuildRelationClosureConventionQueriedConfigName(t *testing.T) {
	for _, tc := range []struct {
		name, pass, nativeName string
		kind                   graph.EdgeKind
		meta                   map[string]any
		resolve                func(graph.Store) int
	}{
		{"express", SynthExpressResolve, "probeMiddleware", graph.EdgeCalls,
			map[string]any{"express_handler_ref": true, "express_ref_name": "probeMiddleware"}, ResolveExpressHandlers},
		{"react", SynthReactResolve, "probeContext", graph.EdgeReferences,
			map[string]any{"via": "react_context"}, ResolveReactHooksContext},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := closureFrameworkNode("app/site.ts", "caller", "typescript", graph.KindFunction)
			endpoint := closureFrameworkNode("lib/endpoint.ts", "probe", "typescript", graph.KindFunction)
			other := closureFrameworkNode("lib/other.ts", "other", "typescript", graph.KindFunction)
			held := closureFrameworkNode("config/package.json", tc.nativeName, "json", graph.KindVariable)
			site := &graph.Edge{From: caller.ID, To: "unresolved::" + tc.nativeName, Kind: tc.kind,
				FilePath: caller.FilePath, Meta: tc.meta}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, site), closureFrameworkFacts(endpoint),
				closureFrameworkFacts(other), closureFrameworkFacts(held)}
			rules := RebuildRelationClosureRules(crossPassSelection(t, tc.pass), nil)
			snap := sealFrameworkClosure(t, rules, facts...)
			requireFrameworkClosure(t, snap, caller, "json")
			requireFrameworkClosure(t, snap, endpoint, "json")
			requireFrameworkClosure(t, snap, other, "")
			var unavailable *store_pebble.ErrLinksNotAvailable
			require.ErrorAs(t, snap.RequireRelationCoverageContext(t.Context(), []string{"go", "javascript", "typescript"}, nil), &unavailable)
			// Neither candidate is preferred or in the caller's directory. The
			// full lookup is ambiguous; the isolated lookup picks the only one.
			full, isolated := crossPassNative(facts, true), crossPassNative(facts, false)
			require.Zero(t, tc.resolve(full))
			crossPassRequireTarget(t, full, caller.ID, tc.kind, site.To)
			require.Equal(t, 1, tc.resolve(isolated))
			crossPassRequireTarget(t, isolated, caller.ID, tc.kind, endpoint.ID)
		})
	}
}
