package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildRelationClosureMainAnyGoReturnOwnerGuards(t *testing.T) {
	const file = "app/flow.go"
	held := closureFrameworkNode("config/package.json", "name", "json", graph.KindVariable)
	rules := RebuildRelationClosureRules(crossPassSelection(t), nil)
	for _, tc := range []struct {
		name   string
		change func(*graph.Edge, *graph.Node)
		want   string
	}{
		{"go_function_control", func(*graph.Edge, *graph.Node) {}, ""},
		{"non_ast_resolved", func(e *graph.Edge, _ *graph.Node) { e.Origin = graph.OriginASTInferred }, "json"},
		{"target_language", func(_ *graph.Edge, n *graph.Node) { n.Language = "typescript" }, "json"},
		{"target_kind", func(_ *graph.Edge, n *graph.Node) { n.Kind = graph.KindVariable }, "json"},
		{"different_file", func(e *graph.Edge, n *graph.Node) {
			n.FilePath = "app/owner.go"
			n.ID = n.FilePath + "::" + n.Name
			e.To = n.ID
		}, "json"},
		{"extra_meta", func(e *graph.Edge, _ *graph.Node) { e.Meta["producer_hint"] = "other" }, "json"},
		{"missing_return_position", func(e *graph.Edge, _ *graph.Node) {
			e.Meta = map[string]any{"producer_hint": "other"}
		}, "json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := closureFrameworkNode(file, "name", "go", graph.KindFunction)
			flow := &graph.Edge{
				From: "unresolved::*.label", To: owner.ID, Kind: graph.EdgeValueFlow, FilePath: file, Line: 3,
				Origin: graph.OriginASTResolved, Meta: map[string]any{"return_position": 0},
			}
			tc.change(flow, owner)
			if flow.Origin != graph.OriginASTResolved {
				// Relations rejects a detached ValueFlow source with this
				// origin. Test the raw projection, not an invalid seal.
				var names []string
				emit := func(kind store_pebble.RebuildRelationClosure, key string) error {
					if kind == store_pebble.RebuildRelationName {
						names = append(names, key)
					}
					return nil
				}
				require.NoError(t, rebuildRelationSiteNames(emit, flow, nil, owner, false, false))
				require.Contains(t, names, "main:any:held-declaration\x00name")
				return
			}

			// Exercise conservative coverage for receipt shapes outside the
			// exact return pattern. The recording extractor remains Go even
			// when the target declaration's language differs.
			recorder := &graph.Node{ID: file, Name: file, FilePath: file, Language: "go", Kind: graph.KindFile}
			nodes := []*graph.Node{recorder}
			if owner.FilePath == file {
				nodes = append(nodes, owner)
			}
			facts := []store_pebble.ParseFacts{rebuildEventFacts(file, "go", nodes, flow), closureFrameworkFacts(held)}
			if owner.FilePath != file {
				facts = append(facts, closureFrameworkFacts(owner))
			}
			snap := sealFrameworkClosure(t, rules, facts...)
			stored := snap.GetOutEdges(flow.From)
			require.Len(t, stored, 1)
			require.Equal(t, flow.To, stored[0].To)
			requireFrameworkClosure(t, snap, recorder, tc.want)
		})
	}
}
