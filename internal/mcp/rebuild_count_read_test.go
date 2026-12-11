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
	// Full primary reply literals derived from checkpoint 1 (623370d08467).
	const wantConnectivity = `{"by_kind":[{"isolated":0,"kind":"function","leaf":0,"total":3}],"dead_weight_by_file":[],"effective_nodes":3,"effective_ratio":1,"freshness":{"pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"isolated":0,"leaf":0,"nominal_nodes":3,"note":"Connectivity health is a graph-EXTRACTION diagnostic, not a code-quality finding. Isolated nodes have zero edges of ANY kind (structural ` + "`defines`/`member_of`" + ` included) — a normally extracted symbol always has at least a structural edge, so an isolated node signals the indexer mis-extracted the symbol, NOT that the code is unused. This is distinct from dead code (analyze kind=dead_code), which reports symbols with zero INCOMING usage edges. That is a narrower signal, not a removal verdict: a call site the resolver left unresolved — an ambiguous member call, a name-only match — leaves the same zero-incoming shape as genuinely unused code, so confirm a dead_code row against the source before removing anything.","sink_only":0,"source_only":0}`
	connectivity := callToolFrame(t, srv, WithSessionID(t.Context(), "connectivity"), "analyze", map[string]any{"kind": "connectivity_health"})
	require.Equal(t, wantConnectivity, rebuildWireText(t, connectivity, false))

	wcc := map[string]any{"kind": "wcc"}
	require.Equal(t, rebuildCountWCC, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", wcc), false))
	const wantKCore = `{"count":3,"freshness":{"pending":["derived","search"],"stage":"contracts"},"index":{"profile":"default"},"kcore":[{"file_path":"repo/src/a.go","id":"middle","k_degree":2,"kind":"function","line":2,"name":"middle"},{"file_path":"repo/src/a.go","id":"seed","k_degree":2,"kind":"function","line":1,"name":"seed"},{"file_path":"repo/src/a.go","id":"tail","k_degree":2,"kind":"function","line":3,"name":"tail"}]}`
	kcore := callToolFrame(t, srv, WithSessionID(t.Context(), "kcore"), "analyze", map[string]any{"kind": "kcore"})
	require.Equal(t, wantKCore, rebuildWireText(t, kcore, false))
	const wantAudit = `{"freshness":{"pending":["derived","search"],"stage":"contracts"},"grade":"A","grade_counts":{"A":3},"index":{"profile":"default"},"mean_score":87,"symbol_count":3,"worst_symbols":[{"file":"repo/src/a.go","grade":"A","id":"seed","line":1,"score":85.1},{"file":"repo/src/a.go","grade":"A","id":"middle","line":2,"score":85.1},{"file":"repo/src/a.go","grade":"A","id":"tail","line":3,"score":90.9}]}`
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"audit_health", nil},
		{"analyze", map[string]any{"kind": "health"}},
	} {
		audit := callToolFrame(t, srv, WithSessionID(t.Context(), "audit-"+call.tool), call.tool, call.args)
		require.Equal(t, wantAudit, rebuildWireText(t, audit, false), call.tool)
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
