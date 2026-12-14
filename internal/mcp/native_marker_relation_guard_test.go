package mcp

import (
	"fmt"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestNativeMarkerRelationGuards(t *testing.T) {
	s, nodes := relationMarkerFixture(t)
	a := nodes["a"][0]
	sg := &query.SubGraph{Nodes: []*graph.Node{a}}
	scope := ResolvedScope{Applied: "workspace"}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "get_callers"
	req.Params.Arguments = map[string]any{"repo": "*"}
	ctx := s.withNativeRelationMarker(t.Context(), req, scope)
	require.True(t, nativeRelationMarkerEnabled(ctx))

	t.Run("json_without_content_stays_unmarked", func(t *testing.T) {
		want := &mcplib.CallToolResult{}
		got := s.markNativeRelationJSON(ctx, &mcplib.CallToolResult{}, sg)
		require.Equal(t, want, got)
	})

	// These are typed final replies, not claims about what the renderers emit.
	t.Run("gcx", func(t *testing.T) {
		const header = "GCX1 tool=get_callers.nodes fields=id"
		nodeRow := a.ID + "\n"
		edges := "GCX1 tool=get_callers.edges fields=from\n" + nodeRow
		for _, tc := range []struct {
			name, body string
			marked     bool
		}{
			{"valid_edge_section", header + "\n" + edges, true},
			{"edge_section_cannot_start_reply", edges, false},
			{"row_error_discards_valid_prefix", header + "\n" + nodeRow + "extra\tfield\n", false},
			{"later_header_error_discards_valid_section", header + "\n" + nodeRow + "GCX1 tool=get_callers.edges\n", false},
			{"unrecognized_section_cannot_vote", header + "\nGCX1 tool=get_callers.notes fields=id\n" + nodeRow, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				want := tc.body
				if tc.marked {
					want = header + " index_backend=native\n" + edges
				}
				got := s.markNativeRelationText(ctx, mcplib.NewToolResultText(tc.body), sg, nativeRelationGCXNodes, nativeMarkerGCX)
				require.Equal(t, mcplib.NewToolResultText(want), got)
			})
		}
	})

	t.Run("toon_missing_row_stays_unmarked", func(t *testing.T) {
		body := func(count int) string { return fmt.Sprintf("nodes[%d]{id}:\n  %q\n", count, a.ID) }
		complete, incomplete := body(1), body(2)
		got := s.markNativeRelationText(ctx, mcplib.NewToolResultText(complete), sg, nativeRelationTOONNodes, nativeMarkerLine)
		require.Equal(t, mcplib.NewToolResultText("index_backend: native\n"+complete), got)
		got = s.markNativeRelationText(ctx, mcplib.NewToolResultText(incomplete), sg, nativeRelationTOONNodes, nativeMarkerLine)
		require.Equal(t, mcplib.NewToolResultText(incomplete), got)
	})

	t.Run("diagram_below_empty_syntax_stays_unmarked", func(t *testing.T) {
		// Neither renderer's empty syntax fits in eight bytes. The Native
		// fallback uses a clipped trim note even when the original graph has A.
		const maxBytes = 8
		for _, format := range []string{"mermaid", "dot"} {
			t.Run(format, func(t *testing.T) {
				req := req
				req.Params.Arguments = map[string]any{"repo": "*", "format": format, "max_bytes": maxBytes}
				plain, err := s.returnSubGraph(t.Context(), req, sg)
				require.NoError(t, err)
				require.Equal(t, mcplib.NewToolResultText(trimBudgetMarker[:maxBytes]), plain)
				marked, err := s.returnSubGraph(ctx, req, sg)
				require.NoError(t, err)
				require.Equal(t, plain, marked)
			})
		}
	})
}
