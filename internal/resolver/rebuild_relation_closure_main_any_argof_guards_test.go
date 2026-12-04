package resolver

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildRelationClosureMainAnyArgOfGuards(t *testing.T) {
	const (
		goFile     = "site/caller.go"
		bare       = "unresolved::watch"
		qualified  = "unresolved::extern::example.org/pkg::Watch"
		bareSource = `package app
func run() { watch(input) }
`
		qualifiedSource = `package app
import "example.org/pkg"
func run() { pkg.Watch(input) }
`
	)
	heldValue := closureFrameworkNode("config/settings.yaml", "watch", "yaml", graph.KindVariable)
	heldType := closureFrameworkNode("legacy/pkg/Watch.java", "Watch", "java", graph.KindType)
	live := closureFrameworkNode("lib/callee.go", "watch", "go", graph.KindFunction)
	live.Meta = map[string]any{"param_count": 2}
	for _, tc := range []struct {
		name, file, source, target string
		meta                       map[string]any
		held                       *graph.Node
		withLive                   bool
		full, isolated             string
	}{
		{
			name: "bare_control", file: goFile, source: bareSource, target: bare,
			held: heldValue, full: bare, isolated: bare,
		},
		// These two off-directory native watch binds: accepted known-wrong for now; a
		// later link-accuracy change must fix or withhold it.
		{
			name: "arg_count", file: goFile, source: bareSource, target: bare,
			meta: map[string]any{"arg_position": 0, "arg_count": 1},
			held: heldValue, withLive: true, full: bare, isolated: live.ID,
		},
		{
			name: "missing_arg_position", file: goFile, source: bareSource, target: bare,
			meta: map[string]any{"arg_count": 1},
			held: heldValue, withLive: true, full: bare, isolated: live.ID,
		},
		{
			// The receipt supplies the Go extractor; native value-callee
			// resolution independently uses the recording file suffix.
			name: "non_go_suffix", file: "site/caller.ts", source: bareSource, target: bare,
			held: heldValue, full: heldValue.ID, isolated: bare,
		},
		{
			name: "qualified_callee", file: goFile, source: qualifiedSource, target: qualified,
			held: heldType, full: heldType.ID, isolated: "dep::example.org/pkg::Watch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := languages.NewGoExtractor().Extract(tc.file, []byte(tc.source))
			require.NoError(t, err)
			t.Cleanup(raw.ReleaseTree)
			var arg *graph.Edge
			for _, e := range raw.Edges {
				if e.Kind == graph.EdgeArgOf && e.To == tc.target {
					require.Nil(t, arg, "fixture must have exactly one matching ArgOf")
					arg = e
				}
			}
			require.NotNil(t, arg)
			require.Equal(t, "unresolved::input", arg.From)
			require.Equal(t, tc.file, arg.FilePath)
			require.Equal(t, graph.OriginASTInferred, arg.Origin)
			require.Equal(t, map[string]any{"arg_position": 0}, arg.Meta)
			// Exercise admissible receipt metadata beyond today's extractor stamp.
			edge := *arg
			if tc.meta != nil {
				edge.Meta = tc.meta
			}
			// Isolate this main lookup from the separately recorded Call;
			// that Call has its own closure routes and would mask the guard.
			facts := []store_pebble.ParseFacts{
				rebuildEventFacts(tc.file, "go", raw.Nodes, &edge),
				closureFrameworkFacts(tc.held),
			}
			if tc.withLive {
				facts = append(facts, closureFrameworkFacts(live))
			}
			for _, includeHeld := range []bool{true, false} {
				native := crossPassNative(facts, includeHeld)
				require.Nil(t, native.GetNode(edge.From))
				resolved := edge
				resolved.Meta = maps.Clone(edge.Meta)
				_, moved := New(native).resolveEdge(&resolved, &ResolveStats{})
				want := tc.isolated
				if includeHeld {
					want = tc.full
				}
				require.Equal(t, want != edge.To, moved, "includeHeld=%t", includeHeld)
				require.Equal(t, want, resolved.To, "includeHeld=%t", includeHeld)
				if want == heldValue.ID {
					require.Equal(t, "value_callee", resolved.Meta["resolution"])
				}
			}

			// Only main linkage is under test. Seal the raw receipt and require
			// the serving coverage error, not merely a projected key match.
			rules := RebuildRelationClosureRules(crossPassSelection(t), nil)
			snap := sealFrameworkClosure(t, rules, facts...)
			stored := snap.GetOutEdges(edge.From)
			require.Len(t, stored, 1)
			require.Equal(t, graph.EdgeArgOf, stored[0].Kind)
			require.Equal(t, edge.To, stored[0].To)
			deferred := ""
			if tc.full != tc.isolated {
				deferred = tc.held.Language
			}
			requireFrameworkClosure(t, snap, raw.Nodes[0], deferred)
		})
	}
}
