package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildFrameworkClosureGoFramePackageQualifier(t *testing.T) {
	t.Run("qualifier_is_not_a_name", func(t *testing.T) {
		for _, tc := range []struct{ pkg, request string }{
			{"mcp", "*LocalReq"},
			{"query", "*query.SubGraph"},
		} {
			const file = "internal/mcp/consumer.go"
			raw, err := languages.NewGoExtractor().Extract(file, []byte(`package mcp
type Controller struct{}
type Response struct{}
func (c *Controller) Handle(req `+tc.request+`) (*Response, error) { return nil, nil }
`))
			require.NoError(t, err)
			var method *graph.Node
			for _, n := range raw.Nodes {
				if n.Kind == graph.KindMethod && n.Name == "Handle" {
					method = n
				}
			}
			require.NotNil(t, method)
			require.Equal(t, tc.pkg, method.Meta["goframe_request_pkg"])
			const config = ".gortex.yaml"
			cfg, err := languages.NewYAMLExtractor().Extract(config, []byte(tc.pkg+": {}\n"))
			require.NoError(t, err)
			require.Len(t, cfg.Nodes, 2)
			require.Equal(t, graph.KindVariable, cfg.Nodes[1].Kind)
			require.Equal(t, tc.pkg, cfg.Nodes[1].Name)
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(method), rebuildEventFacts(config, "yaml", cfg.Nodes, cfg.Edges...)}
			for _, full := range []bool{true, false} {
				require.Zero(t, ResolveGoFrameRoutes(crossPassNative(facts, full)))
			}
			snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthGoFrameRoute), facts...)
			requireFrameworkClosure(t, snap, method, "")
		}
	})
}

func TestRebuildFrameworkClosureGoFrameTaggedHandler(t *testing.T) {
	const req, pkg = "Req", "mcp"
	route := closureFrameworkNode("api/route.go", "Route", "go", graph.KindContract)
	route.Meta = map[string]any{"goframe_request_type": req, "goframe_request_pkg": pkg}
	placeholder := "unresolved::*." + req
	site := &graph.Edge{From: route.ID, To: placeholder, Kind: graph.EdgeCalls, FilePath: route.FilePath, Line: 1,
		Meta: map[string]any{"via": goframeRouteVia, "goframe_request_type": req, "goframe_request_pkg": pkg}}
	live := closureFrameworkNode("api/handler.go", "Handle", "go", graph.KindMethod)
	live.Meta = map[string]any{"goframe_request_type": req, "goframe_request_pkg": pkg}
	held := closureFrameworkNode("legacy/handler.vue", "Handle", "vue", graph.KindMethod)
	held.Meta = map[string]any{"goframe_request_type": req, "goframe_request_pkg": pkg, "goframe_bound": true}
	facts := []store_pebble.ParseFacts{closureFrameworkFacts(route, site), closureFrameworkFacts(live), closureFrameworkFacts(held)}
	for _, full := range []bool{true, false} {
		g := crossPassNative(facts, full)
		require.Equal(t, 1, ResolveGoFrameRoutes(g))
		want := live.ID
		if full {
			want = held.ID
		}
		out := g.GetOutEdges(route.ID)
		require.Len(t, out, 1)
		require.Equal(t, want, out[0].To)
	}
	snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthGoFrameRoute), facts...)
	requireFrameworkClosure(t, snap, route, "vue")
	requireFrameworkClosure(t, snap, live, "vue")
}
