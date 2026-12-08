package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMVPUsageOwnerAndCoverageDenials(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	const file = "repo/usage_guards.ts"
	nodes := []*graph.Node{
		{ID: "middle", Name: "middle", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 1},
		{ID: "seed", Name: "seed", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 2},
	}
	facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript", Nodes: nodes,
		Edges: []*graph.Edge{{From: "seed", To: "middle", Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginASTResolved, Confidence: 1}},
		File:  graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}}
	full := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	srv := serverForGraph(t, usageWireNativeGraph(facts))
	args := map[string]any{"id": "middle", "format": "json", "max_bytes": 0}
	want := usageWirePayload(t, srv, t.Context(), "find_usages", args, 0)
	require.NotEmpty(t, usageWireSites(t, want), "the underlying Native graph can answer")
	srv.pinRebuildAllowsPilot = true
	selected := full
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: selected.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo"}).WithPilotAdmission(), nil
	}
	got := usageWirePayload(t, srv, t.Context(), "find_usages", args, 0)
	usageWireStripRider(t, got, full)
	require.Equal(t, want["edges"], got["edges"], "the Full pin has the row the denial must not expose")

	t.Run("request_does_not_own_pin", func(t *testing.T) {
		got := rebuildWireJSON(t, srv, "find_usages", map[string]any{"id": "middle", "repo": "outside", "format": "json", "max_bytes": 0}, false)
		require.Equal(t, "symbol_not_found", got["condition"])
		require.Equal(t, true, got["recoverable"])
		require.NotContains(t, got, "edges")
	})
	for _, tc := range []struct {
		stage store_pebble.Stage
		need  string
	}{
		{store_pebble.StageFileGraph, "relations"},
		{store_pebble.StageRelations, "contracts"},
	} {
		t.Run(tc.need, func(t *testing.T) {
			selected = stageRebuildProfile(t, store_pebble.FullProfile, 1, tc.stage, nil)
			body := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "find_usages", args), true)
			var got StructuredError
			require.NoError(t, json.Unmarshal([]byte(body), &got))
			require.Equal(t, ErrorCode("stage_pending"), got.ErrorCode)
			require.Equal(t, tc.need, got.Data["need"])
		})
	}
}
