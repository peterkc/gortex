package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMVPUsageGroupWireParity(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const file = "repo/grouped.ts"
	const target, caller = file + "::target", file + "::caller"
	nodes := []*graph.Node{
		{ID: target, Name: "target", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 1},
		{ID: caller, Name: "caller", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 2},
	}
	facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", Nodes: nodes,
		Edges: []*graph.Edge{{From: caller, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginASTResolved, Confidence: 1}},
		File:  graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}}
	native := serverForGraph(t, usageWireNativeGraph(facts))
	full := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	pin := usageWirePilotServer(t, full)
	args := map[string]any{"id": target, "group_by": "file", "format": "json", "max_bytes": 0}

	// The Native body sets a cap that fits its whole group but has no room for the rider.
	nativeBody := rebuildWireText(t, callToolFrame(t, native, t.Context(), "find_usages", args), false)
	for _, tc := range []struct {
		name string
		cap  int
	}{
		{name: "uncapped"},
		{name: "rider_fits", cap: 1024},
		{name: "rider_needs_refit", cap: len(nativeBody)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args["max_bytes"] = tc.cap
			want := usageWirePayload(t, native, t.Context(), "find_usages", args, tc.cap)
			require.Contains(t, string(want["groups"]), `[{"file":"`+file+`","count":1,"uses":[{"line":2,"edge_kind":"calls"`)
			got := usageWirePayload(t, pin, t.Context(), "find_usages", args, tc.cap)
			usageWireStripRider(t, got, full)
			if tc.cap == len(nativeBody) {
				require.Equal(t, json.RawMessage("true"), got["_truncated_by_budget"])
				require.NotEqual(t, want["groups"], got["groups"], "the full Native group cannot fit with the rider")
				return
			}
			require.Equal(t, want["groups"], got["groups"], "the pin must preserve the exact Native group bytes")
		})
	}
}
