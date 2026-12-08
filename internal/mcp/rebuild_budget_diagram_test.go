package mcp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMCPBudgetDiagrams(t *testing.T) {
	// Marker 6 gives the second incoming call a long source ID. Removing
	// that edge and its node saves enough bytes to fit the disclosure too.
	file := "repo/src/" + strings.Repeat("budget", 25) + ".go"
	f := stageRebuildProfileAtPath(t, store_pebble.DefaultProfile, 6, store_pebble.StageSearch, nil, file)
	native := rebuildFixtureServer(t, f, nil)
	pinned := rebuildFixtureServer(t, f, f.pin)
	const note = "1 of 2 edges, 2 of 3 nodes shown (byte budget); pass max_bytes:0 for the full graph\n"
	const minimal = `{"_truncated_by_budget":true,"freshness":{"pending":[],"stage":"search"},"index":{"profile":"default"}}`
	for _, tc := range []struct {
		format, comment, row, edgeMarker, closing string
	}{
		{"dot", "// ", `  "middle" -> "tail" [label="calls" color="#7aa2f7"];` + "\n", " -> ", "}\n"},
		{"mermaid", "%% ", "  middle -->|calls| tail\n", " -->|calls| ", "  class tail,middle function\n"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			ctx := WithSessionID(t.Context(), "budget-diagram-"+tc.format)
			args := map[string]any{"id": "tail", "direction": "in", "edge_kinds": "calls", "format": tc.format, "max_bytes": 0}
			rider := tc.comment + "stage=search pending=[] index.profile=default\n"
			leaf := rebuildWireText(t, callToolFrame(t, native, ctx, "walk_graph", args), false)
			full := rebuildWireText(t, callToolFrame(t, pinned, ctx, "walk_graph", args), false)
			require.Equal(t, 2, strings.Count(leaf, tc.edgeMarker))
			require.Contains(t, leaf, tc.row)
			require.Equal(t, rider+leaf, full, "uncapped pinned changes only the rider")

			// At this cap the whole bare leaf fits, but adding its rider
			// overflows. The one-hop Native rendering plus disclosure fits.
			cap := len(leaf)
			args["max_depth"] = 1
			oneHop := rebuildWireText(t, callToolFrame(t, native, ctx, "walk_graph", args), false)
			delete(args, "max_depth")
			want := rider + oneHop + tc.comment + note
			require.LessOrEqual(t, len(want), cap)
			require.Greater(t, len(full), cap)
			args["max_bytes"] = cap
			require.Equal(t, leaf, rebuildWireText(t, callToolFrame(t, native, ctx, "walk_graph", args), false))

			got := rebuildWireText(t, callToolFrame(t, pinned, ctx, "walk_graph", args), false)
			require.True(t, strings.HasPrefix(got, rider), "capped reply lost diagram rider: %q", got)
			require.True(t, strings.HasSuffix(got, tc.closing+tc.comment+note), "missing diagram closing syntax or budget counts: %q", got)
			require.Contains(t, got, tc.row)
			require.Equal(t, 1, strings.Count(got, tc.edgeMarker))
			require.LessOrEqual(t, len(got), cap)
			require.Equal(t, want, got)

			args["max_bytes"] = len(minimal)
			require.Equal(t, minimal, rebuildWireText(t, callToolFrame(t, pinned, ctx, "walk_graph", args), false))
			args["max_bytes"] = len(minimal) - 1
			require.Equal(t, "freshness exceeds max_bytes", rebuildWireText(t, callToolFrame(t, pinned, ctx, "walk_graph", args), true))
		})
	}
}
