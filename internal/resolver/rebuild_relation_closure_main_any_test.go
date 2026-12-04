package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildRelationClosureMainAnyGoDataflow(t *testing.T) {
	const file = "app/caller.go"
	raw, err := languages.NewGoExtractor().Extract(file, []byte(`package app
import "path/filepath"
type config struct{ Name string }
func run(cfg config, watch func(string)) string {
    name := cfg.Name
    watch(filepath.Join(name, "package.json"))
    return name
}
`))
	require.NoError(t, err)
	var local *graph.Node
	var flow, arg *graph.Edge
	for _, n := range raw.Nodes {
		if n.Kind == graph.KindLocal && n.Name == "name" {
			local = n
		}
	}
	require.NotNil(t, local)
	for _, e := range raw.Edges {
		switch {
		case e.Kind == graph.EdgeValueFlow && e.To == local.ID:
			flow = e
		case e.Kind == graph.EdgeArgOf && e.To == "unresolved::watch":
			arg = e
		}
	}
	require.NotNil(t, flow)
	require.NotNil(t, arg)
	require.Equal(t, "unresolved::*.Name", flow.From)
	require.Equal(t, "unresolved::extern::path/filepath::Join", arg.From)

	goFacts := rebuildEventFacts(file, "go", raw.Nodes, flow, arg)
	rules := RebuildRelationClosureRules(crossPassSelection(t, SynthExpressResolve, SynthReactResolve), nil)
	t.Run("settled_local", func(t *testing.T) {
		const configFile = "config/package.json"
		cfg, err := languages.NewJSONExtractor().Extract(configFile, []byte(`{"name":"fixture"}`))
		require.NoError(t, err)
		require.Len(t, cfg.Nodes, 2)
		require.Equal(t, graph.KindVariable, cfg.Nodes[1].Kind)
		require.Equal(t, "name", cfg.Nodes[1].Name)
		configFacts := rebuildEventFacts(configFile, "json", cfg.Nodes, cfg.Edges...)
		native := crossPassNative([]store_pebble.ParseFacts{goFacts, configFacts}, true)
		require.Nil(t, native.GetNode(flow.From))
		require.False(t, dataflowCalleeTargetShape(flow.To))
		snap := sealFrameworkClosureWithLink(t, rules, func(b *store_pebble.BuildStore) {
			var sawArg bool
			require.NoError(t, b.RebuildView().VisitLinkPendingPages(t.Context(), 64, 1<<20, func(page []*graph.Edge) error {
				for _, e := range page {
					require.NotEqual(t, flow.To, e.To, "a concrete local is not a main name lookup")
					sawArg = sawArg || e.Kind == arg.Kind && e.From == arg.From && e.To == arg.To
				}
				return nil
			}))
			require.True(t, sawArg, "the fixture must have a live pending lookup")
		}, goFacts, configFacts)
		requireFrameworkClosure(t, snap, local, "")
	})
	t.Run("bare_argument", func(t *testing.T) {
		const configFile = "config/settings.yaml"
		cfg, err := languages.NewYAMLExtractor().Extract(configFile, []byte("watch: true\n"))
		require.NoError(t, err)
		require.Len(t, cfg.Nodes, 2)
		require.Equal(t, graph.KindVariable, cfg.Nodes[1].Kind)
		require.Equal(t, "watch", cfg.Nodes[1].Name)
		configFacts := rebuildEventFacts(configFile, "yaml", cfg.Nodes, cfg.Edges...)
		facts := []store_pebble.ParseFacts{goFacts, configFacts}
		for _, includeHeld := range []bool{true, false} {
			native := crossPassNative(facts, includeHeld)
			require.Nil(t, native.GetNode(arg.From))
			edge := *arg
			_, moved := New(native).resolveEdge(&edge, &ResolveStats{})
			require.False(t, moved)
			require.Equal(t, *arg, edge)
		}
		snap := sealFrameworkClosure(t, rules, facts...)
		requireFrameworkClosure(t, snap, local, "")
	})
	// The native bind of the shadowed watch parameter: accepted known-wrong for
	// now; a later link-accuracy change must fix or withhold it.
	t.Run("bare_argument_with_held_callable", func(t *testing.T) {
		for _, language := range []string{"python", ""} {
			callee := closureFrameworkNode("config/callback.py", "watch", language, graph.KindFunction)
			facts := []store_pebble.ParseFacts{goFacts, rebuildEventFacts(callee.FilePath, "python", []*graph.Node{callee})}
			for _, includeHeld := range []bool{true, false} {
				edge := *arg
				native := crossPassNative(facts, includeHeld)
				_, moved := New(native).resolveEdge(&edge, &ResolveStats{})
				require.Equal(t, includeHeld, moved)
				want := arg.To
				if includeHeld {
					want = callee.ID
				}
				require.Equal(t, want, edge.To)
			}
			snap := sealFrameworkClosure(t, rules, facts...)
			requireFrameworkClosure(t, snap, local, "python")
		}
	})
}

func TestRebuildRelationClosureMainAnyUnclassifiedValueCallee(t *testing.T) {
	caller := closureFrameworkNode("site/caller.ts", "run", "vue", graph.KindFunction)
	callee := closureFrameworkNode("config/value.vue", "watch", "vue", graph.KindVariable)
	edge := &graph.Edge{From: caller.ID, To: "unresolved::watch", Kind: graph.EdgeCalls, FilePath: caller.FilePath}
	facts := []store_pebble.ParseFacts{
		rebuildEventFacts(caller.FilePath, "typescript", []*graph.Node{caller}, edge),
		closureFrameworkFacts(callee),
	}
	native := crossPassNative(facts, true)
	resolved := *edge
	_, moved := New(native).resolveEdge(&resolved, &ResolveStats{})
	require.True(t, moved)
	require.Equal(t, callee.ID, resolved.To)
	require.Equal(t, "value_callee", resolved.Meta["resolution"])
	rules := RebuildRelationClosureRules(crossPassSelection(t, SynthExpressResolve, SynthReactResolve), nil)
	snap := sealFrameworkClosure(t, rules, facts...)
	var partial *store_pebble.ErrLinksNotAvailable
	err := snap.RequireRelationCoverageContext(t.Context(), []string{"typescript"}, []string{caller.FilePath})
	require.ErrorAs(t, err, &partial)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{
		FilePath: caller.FilePath, SupportedLanguage: "typescript", DeferredLanguage: "vue", Cause: "held-scope", Count: 1,
	}}, partial.Affected)
}

func TestRebuildRelationClosureMainAnyGoReturnOwner(t *testing.T) {
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "1")
	const file = "app/caller.go"
	const ownerID, fieldID = file + "::record.name", file + "::record.label"
	raw, err := languages.NewGoExtractor().Extract(file, []byte(`package app
type record struct{ label string }
func (r record) name() string {
    return r.label
}
`))
	require.NoError(t, err)
	var flow, read *graph.Edge
	for _, e := range raw.Edges {
		switch {
		case e.Kind == graph.EdgeValueFlow && e.To == ownerID:
			require.Nil(t, flow)
			flow = e
		case e.Kind == graph.EdgeReads && e.From == ownerID && e.To == "unresolved::*.label":
			require.Nil(t, read)
			read = e
		}
	}
	require.NotNil(t, flow)
	require.NotNil(t, read)
	require.Equal(t, read.Line, flow.Line)
	require.Equal(t, read.To, flow.From)
	require.Equal(t, graph.OriginASTResolved, flow.Origin)
	require.Equal(t, map[string]any{"return_position": 0}, flow.Meta)

	const configFile = "config/package.json"
	cfg, err := languages.NewJSONExtractor().Extract(configFile, []byte(`{"name":"fixture"}`))
	require.NoError(t, err)
	require.Len(t, cfg.Nodes, 2)
	require.Equal(t, graph.KindVariable, cfg.Nodes[1].Kind)
	require.Equal(t, "name", cfg.Nodes[1].Name)
	facts := []store_pebble.ParseFacts{
		rebuildEventFacts(file, "go", raw.Nodes, flow, read),
		rebuildEventFacts(configFile, "json", cfg.Nodes, cfg.Edges...),
	}

	// The real read still binds and repoints the source of the return flow.
	// The unrelated JSON name cannot change either endpoint.
	for _, includeHeld := range []bool{false, true} {
		native := crossPassNative(facts, includeHeld)
		require.Nil(t, native.GetNode(flow.From))
		_, err := New(native).ResolveAllContext(t.Context())
		require.NoError(t, err)
		want := *flow
		want.From = fieldID
		require.Equal(t, []*graph.Edge{&want}, native.GetInEdges(ownerID))
	}

	rules := RebuildRelationClosureRules(crossPassSelection(t, SynthExpressResolve, SynthReactResolve), nil)
	snap := sealFrameworkClosure(t, rules, facts...)
	require.NoError(t, snap.RequireRelationCoverageContext(t.Context(), []string{"go"}, []string{file}))
}
