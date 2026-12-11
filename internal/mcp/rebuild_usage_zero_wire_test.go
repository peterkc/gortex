package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMVPUsageZeroCaveat(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const file = "repo/src/zero.ts"
	const target = file + "::Target"
	const unused = file + "::Unused"
	const source = file + "::Consumer"
	facts := store_pebble.ParseFacts{
		EffectiveLanguage: "typescript",
		File:              graph.FileMetaRow{FilePath: file, NodeCount: 4},
		Nodes: []*graph.Node{
			{ID: file, Kind: graph.KindFile, Name: "zero.ts", FilePath: file, Language: "typescript", RepoPrefix: "repo"},
			{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: file, Language: "typescript", RepoPrefix: "repo"},
			{ID: unused, Kind: graph.KindFunction, Name: "Unused", FilePath: file, Language: "typescript", RepoPrefix: "repo"},
			{ID: source, Kind: graph.KindFunction, Name: "Consumer", FilePath: file, Language: "typescript", RepoPrefix: "repo"},
		},
		Edges: []*graph.Edge{
			{From: file, To: target, Kind: graph.EdgeDefines, FilePath: file, Line: 1},
			{From: file, To: unused, Kind: graph.EdgeDefines, FilePath: file, Line: 2},
			{From: source, To: "unresolved::Target", Kind: graph.EdgeTypedAs, FilePath: file, Line: 3},
		},
	}
	native := serverForGraph(t, usageWireNativeGraph(facts))
	f := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	pin := usageWirePilotServer(t, f)
	for _, tool := range []string{"find_usages", "get_callers"} {
		t.Run(tool, func(t *testing.T) {
			for _, tc := range []struct {
				name, id string
				class    graph.ZeroEdgeClass
			}{
				{"placeholder_evidence", target, graph.ZeroEdgeCoverageIncomplete},
				{"no_evidence", unused, graph.ZeroEdgeLikelyUnused},
			} {
				t.Run(tc.name, func(t *testing.T) {
					args := map[string]any{"id": tc.id, "format": "json", "max_bytes": 0, "min_tier": graph.OriginTextMatched}
					want := usageWirePayload(t, native, t.Context(), tool, args, 0)
					got := usageWirePayload(t, pin, t.Context(), tool, args, 0)
					usageWireStripRider(t, got, f)
					for _, fields := range []map[string]json.RawMessage{want, got} {
						require.Empty(t, usageWireSites(t, fields))
						require.NotContains(t, fields, "name_only_candidates")
					}
					var wantCaveat, gotCaveat graph.ZeroEdgeCaveat
					require.NoError(t, json.Unmarshal(want["caveat"], &wantCaveat))
					require.Equal(t, tc.class, wantCaveat.Class, "Native caveat")
					require.NoError(t, json.Unmarshal(got["caveat"], &gotCaveat))
					require.Equal(t, wantCaveat, gotCaveat, "Full pin caveat")
				})
			}
		})
	}
}
