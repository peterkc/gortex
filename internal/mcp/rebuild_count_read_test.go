package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/query"
)

const (
	rebuildCountMixed    = `{"data":{"languages":["python"]},"error_code":"links_not_available","freshness":{"complete":false,"coverage":"links not available for python","pending":["contracts","derived","search"],"stage":"relations"},"message":"links not available for python"}`
	rebuildCountOmission = `{"error_code":"contract_coverage_incomplete","freshness":{"complete":false,"coverage":"contract coverage is incomplete in the requested scope","pending":["derived","search"],"stage":"contracts"},"message":"contract coverage is incomplete in the requested scope"}`
	rebuildCountWCC      = `{"components":[{"id":0,"members":["middle","seed","tail"],"size":3}],"freshness":{"pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"kind":"wcc","total":1}`
	rebuildCountWCCMulti = `{"components":[{"id":0,"members":["middle","seed","tail"],"size":3}],"freshness":{"complete":false,"coverage":"cross-repository links not included (deferred to b4)","pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"kind":"wcc","total":1}`
	rebuildCountWCCEmpty = `{"components":[],"freshness":{"pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"kind":"wcc","total":0}`
)

func bindRebuildCountFixture(srv *Server, f *rebuildProfileFixture, workspace string) {
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo", WorkspaceID: workspace}, nil
	}
}

func TestRebuildMCPCountToolsRefuseDeferredLinks(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, []string{"python"})
	f.publish(t, f.outlineRelations)
	f.counts(t, 4, 4)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"graph_stats", "graph_stats", nil},
		{"connectivity_health", "analyze", map[string]any{"kind": "connectivity_health"}},
		{"wcc", "analyze", map[string]any{"kind": "wcc"}},
		{"kcore", "analyze", map[string]any{"kind": "kcore"}},
		{"audit_health", "audit_health", nil},
		{"health_alias", "analyze", map[string]any{"kind": "health"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := callToolFrame(t, srv, t.Context(), tc.tool, tc.args)
			require.Equal(t, rebuildCountMixed, rebuildWireText(t, frame, true))
		})
	}
	f.counts(t, 4, 4)
}

func TestRebuildMCPCountToolsLease(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 8, store_pebble.StageFileGraph, nil)
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	f.counts(t, 4, 6)
	snap := f.head.OpenSnapshot()
	foreign, err := snap.GetNodeContext(t.Context(), "sibling/src/b.go::Reachable")
	require.NoError(t, err)
	require.NotNil(t, foreign)
	require.NoError(t, snap.Close())
	srv := rebuildFixtureServer(t, f, nil)
	srv.graph.AddNode(&graph.Node{ID: "native_only", Name: "NativeOnly", Kind: graph.KindFunction, FilePath: "repo/native.go", RepoPrefix: "repo"})
	require.Equal(t, 5, srv.graph.NodeCount())
	bindRebuildCountFixture(srv, f, "")

	stats := rebuildWireJSONContext(t, WithSessionID(t.Context(), "stats"), srv, "graph_stats", nil, false)
	require.Equal(t, float64(3), stats["total_nodes"])
	require.Equal(t, float64(5), stats["total_edges"])
	require.Equal(t, map[string]any{"function": float64(3)}, stats["by_kind"])
	require.Equal(t, map[string]any{"go": float64(3)}, stats["by_language"])
	require.NotContains(t, stats, "per_repo_counts")
	require.NotContains(t, stats, "edge_identity_revisions")
	connectivity := rebuildWireJSONContext(t, WithSessionID(t.Context(), "connectivity"), srv, "analyze", map[string]any{"kind": "connectivity_health"}, false)
	require.Equal(t, float64(3), connectivity["nominal_nodes"])
	require.Equal(t, float64(0), connectivity["isolated"])

	wcc := map[string]any{"kind": "wcc"}
	require.Equal(t, rebuildCountWCC, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", wcc), false))
	kcore := rebuildWireJSONContext(t, WithSessionID(t.Context(), "kcore"), srv, "analyze", map[string]any{"kind": "kcore"}, false)
	require.Equal(t, []string{"middle", "seed", "tail"}, rebuildResultIDs(t, kcore, "kcore"))
	for _, row := range kcore["kcore"].([]any) {
		require.Equal(t, float64(2), row.(map[string]any)["k_degree"])
	}
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"audit_health", nil},
		{"analyze", map[string]any{"kind": "health"}},
	} {
		audit := rebuildWireJSONContext(t, WithSessionID(t.Context(), "audit-"+call.tool), srv, call.tool, call.args, false)
		require.Equal(t, float64(3), audit["symbol_count"])
		require.Equal(t, float64(87), audit["mean_score"])
	}

	unavailable := rebuildWireJSON(t, srv, "analyze", map[string]any{"kind": "kcore", "node_kinds": "param"}, true)
	require.Equal(t, "group_off", unavailable["error_code"])

	shared := newSharedWorkspaceServer(t, true)
	srv.multiIndexer = shared.srv.multiIndexer
	ws := shared.srv.multiIndexer.ReposInWorkspace("shared-ws")
	require.Greater(t, len(ws), 1)
	bindRebuildCountFixture(srv, f, "shared-ws")
	require.Equal(t, rebuildCountWCCMulti, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", wcc), false))
	require.True(t, ws["repo-b"])
	const wantOtherRepo = `{"components":[],"freshness":{"complete":false,"coverage":"cross-repository links not included (deferred to b4)","pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"kind":"wcc","total":0}`
	args := map[string]any{"kind": "wcc", "repo": "repo-b"}
	require.Equal(t, wantOtherRepo, rebuildWireText(t, callToolFrame(t, srv, WithSessionID(t.Context(), "other-repo"), "analyze", args), false))
	stats = rebuildWireJSONContext(t, WithSessionID(t.Context(), "multi-stats"), srv, "graph_stats", nil, false)
	require.Equal(t, map[string]any{"repo": map[string]any{"total_nodes": float64(3), "total_edges": float64(5)}}, stats["per_repo"])
	require.NotContains(t, stats, "per_repo_counts")

	bindRebuildCountFixture(srv, f, "")
	wrong := outlineBoundContext(srv, "count-scope-disjoint", "", map[string]bool{"repo-b": true})
	require.Equal(t, rebuildCountWCCEmpty, rebuildWireText(t, callToolFrame(t, srv, wrong, "analyze", wcc), false))
}

func TestRebuildMCPCountToolsStageAndContracts(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 10, store_pebble.StageFileGraph, nil)
	f.counts(t, 4, 0)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	args := map[string]any{"kind": "wcc"}
	const wantRelations = `{"data":{"need":"relations","published":"file_graph"},"error_code":"stage_pending","freshness":{"complete":false,"pending":["relations","contracts","derived","search"],"stage":"file_graph"},"message":"stage relations is pending (published through file_graph)"}`
	const wantContracts = `{"data":{"need":"contracts","published":"relations"},"error_code":"stage_pending","freshness":{"complete":false,"pending":["contracts","derived","search"],"stage":"relations"},"message":"stage contracts is pending (published through relations)"}`
	require.Equal(t, wantRelations, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", args), true))
	f.publish(t, f.outlineRelations)
	require.Equal(t, wantContracts, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", args), true))
	f.publish(t, f.outlineContracts)
	f.counts(t, 4, 6)
	require.Equal(t, rebuildCountOmission, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", args), true))
}

func TestRebuildCountGraphSkipsNodeFreeCrossRepoEdges(t *testing.T) {
	g := graph.New()
	n := &graph.Node{ID: "repo/a.go::Caller", Name: "Caller", Kind: graph.KindFunction, RepoPrefix: "repo", FilePath: "repo/a.go"}
	g.AddNode(n)
	const foreign = "foreign/b.go::Callee"
	const localExternal = "external::error"
	require.Nil(t, g.GetNode(foreign))
	require.Nil(t, g.GetNode(localExternal))
	read := &rebuildCountGraph{Reader: g, ctx: t.Context(), byID: map[string]*graph.Node{n.ID: n}}
	local := &graph.Edge{From: n.ID, To: localExternal, Kind: graph.EdgeCalls}
	flagged := &graph.Edge{From: n.ID, To: foreign, Kind: graph.EdgeCalls, CrossRepo: true}
	indexed := &graph.Edge{From: n.ID, To: foreign, Kind: graph.EdgeCrossRepoCalls}
	require.Equal(t, []*graph.Edge{local}, read.keepEdges([]*graph.Edge{local, flagged, indexed}))
}

func TestRebuildMCPCountComponentsKeepsDirection(t *testing.T) {
	// The public pin does not admit SCC. Call the shared handler directly to
	// ensure a future directed caller cannot get WCC from the pinned branch.
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, nil)
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	f.counts(t, 4, 4)
	srv := rebuildFixtureServer(t, f, nil)
	snap := f.head.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	read := &rebuildRead{snapshot: snap, checkout: RebuildSnapshotPin{RepoPrefix: "repo"}}
	ctx := context.WithValue(t.Context(), rebuildReadKey{}, read)
	require.NoError(t, srv.prepareRebuildCounts(ctx, read, query.QueryOptions{}))
	res, err := srv.handleAnalyzeConnectedComponents(ctx, mcp.CallToolRequest{}, true)
	require.NoError(t, err)
	require.False(t, res.IsError)
	text, ok := singleTextContent(res)
	require.True(t, ok)
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &obj))
	require.Equal(t, "scc", obj["kind"])
	require.Equal(t, float64(4), obj["total"])
	for _, row := range obj["components"].([]any) {
		require.Equal(t, float64(1), row.(map[string]any)["size"])
	}
}
