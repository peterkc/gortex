package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMCPTracePathStagesAndLease(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 8, store_pebble.StageFileGraph, nil)
	srv := rebuildFixtureServer(t, f, nil)
	args := map[string]any{"source_id": "seed", "sink_id": "tail", "include_references": false, "format": "json"}
	// Native has a two-hop Calls path but not the shorter selected Matches edge.
	native := rebuildWireJSON(t, srv, "trace_path", args, false)
	require.Equal(t, []any{"seed", "middle", "tail"}, native["paths"].([]any)[0].(map[string]any)["nodes"])

	pins, releases := 0, 0
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		pins++
		return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() { releases++ }, RepoPrefix: "repo"}, nil
	}
	const wantRelations = `{"data":{"need":"relations","published":"file_graph"},"error_code":"stage_pending","freshness":{"complete":false,"pending":["relations","contracts","derived","search"],"stage":"file_graph"},"message":"stage relations is pending (published through file_graph)"}`
	require.Equal(t, wantRelations, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "trace_path", args), true)) // RED: stage selection
	f.publish(t, f.outlineRelations)
	const wantContracts = `{"data":{"need":"contracts","published":"relations"},"error_code":"stage_pending","freshness":{"complete":false,"pending":["contracts","derived","search"],"stage":"relations"},"message":"stage contracts is pending (published through relations)"}`
	require.Equal(t, wantContracts, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "trace_path", args), true)) // mutant: incomplete Contracts gate
	f.publish(t, f.outlineContracts)
	f.reopen(t)
	got := rebuildWireJSON(t, srv, "trace_path", args, false)
	require.Equal(t, true, got["found"])
	path := got["paths"].([]any)[0].(map[string]any)
	require.Equal(t, []any{"seed", "tail"}, path["nodes"]) // mutant: native reader
	edges := path["edges"].([]any)
	require.Len(t, edges, 1)
	require.Equal(t, "matches", edges[0].(map[string]any)["kind"])
	require.Equal(t, map[string]any{"stage": "contracts", "pending": []any{"derived", "search"}}, got["freshness"])
	require.Equal(t, map[string]any{"profile": "default"}, got["index"])

	const same = `{"found":true,"freshness":{"pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"paths":[{"confidence":1,"length":0,"nodes":["seed"]}],"sink_id":"seed","source_id":"seed"}`
	alias := map[string]any{"operation": "path", "target": map[string]any{"symbol": "seed"}, "to": map[string]any{"symbol": "seed"}, "format": "json"}
	require.Equal(t, same, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "trace", alias), false))

	foreign := "sibling/src/b.go::Reachable"
	snap := f.head.OpenSnapshot()
	n, err := snap.GetNodeContext(t.Context(), foreign)
	require.NoError(t, err)
	require.NotNil(t, n)
	require.Equal(t, "sibling", n.RepoPrefix)
	require.NoError(t, snap.Close())
	args["sink_id"] = foreign
	outside := rebuildWireJSON(t, srv, "trace_path", args, false)
	require.Equal(t, "sink_not_found", outside["gap"].(map[string]any)["reason"]) // mutant: no scope filter
	require.Equal(t, 5, pins)
	require.Equal(t, pins, releases)
}

func TestRebuildMCPTracePathMixedAndCapabilities(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, []string{"python"})
	f.publish(t, f.outlineRelations)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	args := map[string]any{"source_id": "seed", "sink_id": "tail", "format": "gcx"}
	require.Equal(t, rebuildCountMixed, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "trace_path", args), true)) // mutant: Contracts before D72

	args["require_complete"] = true
	got := rebuildWireJSON(t, srv, "trace_path", args, true)
	require.Equal(t, "unsupported", got["error_code"])
	alias := map[string]any{"operation": "path", "target": map[string]any{"symbol": "seed"}, "to": map[string]any{"symbol": "tail"}, "options": map[string]any{"required_capabilities": []string{"graph.incoming_edges"}}}
	got = rebuildWireJSON(t, srv, "trace", alias, true)
	require.Equal(t, "unsupported", got["error_code"])

	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{}, store_pebble.ErrNotPublished
	}
	delete(args, "require_complete")
	const notPublished = `{"error_code":"not_published","message":"no head has been published"}`
	require.Equal(t, notPublished, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "trace_path", args), true))
}
