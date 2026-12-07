package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMCPExploreRelations(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 8, store_pebble.StageFileGraph, nil)
	f.counts(t, 4, 0)
	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
	}
	const wantPending = `{"data":{"need":"relations","published":"file_graph"},"error_code":"stage_pending","freshness":{"complete":false,"pending":["relations","contracts","derived","search"],"stage":"file_graph"},"message":"stage relations is pending (published through file_graph)"}`
	const wantTask = `stage=relations pending=["contracts","derived","search"] complete=false index.profile=default
EXPLORE — Middle

DECLARATIONS AND DIRECT RELATIONS
These are provisional declaration matches with direct relationship evidence. No ranked result is claimed. Continue the task.

1. middle  function  ·  repo/src/a.go:2  ·  id: middle
   ^ callers: seed (repo/src/a.go:1)
   v calls:   tail (repo/src/a.go:3)`
	const wantLocalize = `{"completion":{"allowed_tool_calls":0,"contract_version":2,"enforceable":false,"instruction":"These are provisional declaration matches with direct relationship evidence. No ranked result is claimed. Continue the task.","required_action":"continue_task","scope":"localization","state":"localized"},"evidence":[{"callees":["tail"],"callers":["seed"],"file":"repo/src/a.go","id":"middle","kind":"function","line":2,"name":"middle","rank":1}],"files":["repo/src/a.go"],"freshness":{"complete":false,"pending":["contracts","derived","search"],"stage":"relations"},"index":{"profile":"default"},"scope":"declarations","symbols":["middle"],"terminal":false}`
	t.Run("file_graph", func(t *testing.T) {
		ctx := WithSessionID(t.Context(), t.Name())
		for _, op := range []string{"task", "localize"} {
			args := map[string]any{"operation": op, "task": "Middle", requiredCapabilitiesArgName: []string{"graph.incoming_edges"}}
			got := rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), true)
			require.Equal(t, wantPending, got)
		}
		require.Equal(t, rebuildExploreHit, rebuildExploreText(t, srv, ctx, "localize", "Middle", false))
	})
	f.publish(t, f.outlineRelations)
	f.counts(t, 4, 5)
	t.Run("relations", func(t *testing.T) {
		ctx := WithSessionID(t.Context(), t.Name())
		require.Equal(t, wantTask, rebuildExploreText(t, srv, ctx, "task", "Middle", false))
		args := map[string]any{"operation": "localize", "task": "Middle", "options": map[string]any{requiredCapabilitiesArgName: []string{"graph.incoming_edges"}}}
		require.Equal(t, wantLocalize, rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), false))
		snap := f.head.OpenSnapshot()
		defer func() { require.NoError(t, snap.Close()) }()
		out, err := snap.ReadKindAdjacency(t.Context(), "seed", graph.DirectionForward, []graph.EdgeKind{graph.EdgeCalls, graph.EdgeMatches})
		require.NoError(t, err)
		var ids []string
		for _, e := range out.Edges {
			require.Equal(t, graph.EdgeCalls, e.Kind)
			ids = append(ids, e.To)
		}
		require.ElementsMatch(t, []string{"middle", "sibling/src/b.go::Reachable"}, ids)
		got := rebuildWireJSONContext(t, ctx, srv, "explore", map[string]any{"operation": "localize", "task": "Seed"}, false)
		row := got["evidence"].([]any)[0].(map[string]any)
		require.Equal(t, []any{"middle"}, row["callees"], "pre-Contracts and lease ceilings")
		require.Equal(t, []any{"tail"}, row["callers"], "native incoming References")
		contractReq := map[string]any{"operation": "localize", "task": "Seed", requiredCapabilitiesArgName: []string{"graph.contracts"}}
		refusal := rebuildWireJSONContext(t, ctx, srv, "explore", contractReq, true)
		require.Equal(t, "contracts", refusal["data"].(map[string]any)["need"])
	})
	f.publish(t, f.outlineContracts)
	f.counts(t, 4, 6)
	t.Run("contracts", func(t *testing.T) {
		ctx := WithSessionID(t.Context(), t.Name())
		snap := f.head.OpenSnapshot()
		defer func() { require.NoError(t, snap.Close()) }()
		require.NoError(t, snap.RequireStage(store_pebble.StageContracts))
		out, err := snap.ReadKindAdjacency(t.Context(), "seed", graph.DirectionForward, []graph.EdgeKind{graph.EdgeMatches})
		require.NoError(t, err)
		require.Len(t, out.Edges, 1)
		require.Equal(t, "tail", out.Edges[0].To)
		got := rebuildWireJSONContext(t, ctx, srv, "explore", map[string]any{"operation": "localize", "task": "Seed"}, false)
		require.Equal(t, []any{"middle", "tail"}, got["evidence"].([]any)[0].(map[string]any)["callees"])
		got = rebuildWireJSONContext(t, ctx, srv, "explore", map[string]any{"operation": "localize", "task": "Tail"}, false)
		require.Equal(t, []any{"middle", "seed"}, got["evidence"].([]any)[0].(map[string]any)["callers"])
	})
	t.Run("mixed", func(t *testing.T) {
		ctx := WithSessionID(t.Context(), t.Name())
		const mixedTask = `stage=relations pending=["contracts","derived","search"] complete=false links not available for python index.profile=default
EXPLORE — Middle

DECLARATION-ONLY
These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task.

1. middle  function  ·  repo/src/a.go:2  ·  id: middle`
		const mixedLocalize = `{"completion":{"allowed_tool_calls":0,"contract_version":2,"enforceable":false,"instruction":"These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task.","required_action":"continue_task","scope":"localization","state":"localized"},"evidence":[{"file":"repo/src/a.go","id":"middle","kind":"function","line":2,"name":"middle","rank":1}],"files":["repo/src/a.go"],"freshness":{"complete":false,"coverage":"links not available for python","pending":["contracts","derived","search"],"stage":"relations"},"index":{"profile":"default"},"scope":"declarations","symbols":["middle"],"terminal":false}`
		const wantRefusal = `{"data":{"languages":["python"]},"error_code":"links_not_available","freshness":{"complete":false,"coverage":"links not available for python","pending":["contracts","derived","search"],"stage":"relations"},"message":"links not available for python"}`
		mixed := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, []string{"python"})
		mixed.publish(t, mixed.outlineRelations)
		mixed.counts(t, 4, 4)
		s := rebuildFixtureServer(t, mixed, nil)
		s.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
			return RebuildSnapshotPin{Snapshot: mixed.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
		}
		require.Equal(t, mixedLocalize, rebuildExploreText(t, s, ctx, "localize", "Middle", false))
		require.Equal(t, mixedTask, rebuildExploreText(t, s, ctx, "task", "Middle", false))
		for _, tc := range []struct{ op, task string }{{"task", "MissingDecl"}, {"localize", "Middle"}} {
			req := map[string]any{"operation": tc.op, "task": tc.task, "options": map[string]any{requiredCapabilitiesArgName: []string{"graph.incoming_edges"}}}
			got := rebuildWireText(t, callToolFrame(t, s, ctx, "explore", req), true)
			require.Equal(t, wantRefusal, got)
		}
	})
}
