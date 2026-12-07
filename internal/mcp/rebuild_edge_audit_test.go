package mcp

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const rebuildEdgeAuditWire = `{"call_tiers":{"ast_inferred":1},"edge_tiers":{"ast_inferred":1},"freshness":{"pending":["derived","search"],"stage":"contracts"},"graph_integrity":{"persisted":{"status":"supported","total_rows":0},"since_open":{"status":"unsupported","totals":{}}},"index":{"profile":"default"},"summary":{"high_confidence_call_pct":0,"total_call_edges":1,"total_edges":1},"test_only_targets":{"count":0},"unimplemented_interfaces":{"count":0},"weak_call_edges":{"count":0}}`

func TestRebuildMCPEdgeAuditWire(t *testing.T) {
	f := stageRebuildArchitecture(t, false, false, "")
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	srv := rebuildFixtureServer(t, f, nil)
	args := map[string]any{"kind": "edge_audit", "format": "json"}
	const file = "repo/main.go"
	const main, helper = file + "::main", file + "::helper"
	srv.graph.AddBatch([]*graph.Node{
		{ID: file, Kind: graph.KindFile, FilePath: file, RepoPrefix: "repo"},
		{ID: main, Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo"},
		{ID: helper, Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo"},
	}, []*graph.Edge{{From: main, To: helper, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginASTInferred}})
	native := rebuildWireJSON(t, srv, "analyze", args, false)
	require.Contains(t, native, "graph_integrity")
	srv.graph.AddEdge(&graph.Edge{From: helper, To: main, Kind: graph.EdgeCalls, FilePath: file, Line: 3, Origin: graph.OriginTextMatched})
	bindRebuildCountFixture(srv, f, "")
	require.Equal(t, rebuildEdgeAuditWire, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", args), false))
	pinned := rebuildWireJSON(t, srv, "analyze", args, false)
	delete(native, "graph_integrity") // rule A′ excludes this field only
	delete(pinned, "graph_integrity")
	delete(pinned, "freshness") // verify the pinned envelope separately above
	delete(pinned, "index")
	require.Equal(t, native, pinned)
}

func TestRebuildMCPEdgeAuditProof(t *testing.T) {
	args := map[string]any{"kind": "edge_audit", "format": "json"}
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 10, store_pebble.StageFileGraph, nil)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	obj := rebuildWireJSON(t, srv, "analyze", args, true)
	require.Equal(t, map[string]any{"need": "relations", "published": "file_graph"}, obj["data"])
	f.publish(t, f.outlineRelations)
	obj = rebuildWireJSON(t, srv, "analyze", args, true)
	require.Equal(t, map[string]any{"need": "contracts", "published": "relations"}, obj["data"])
	f.publish(t, f.outlineContracts)
	require.Equal(t, rebuildCountOmission, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", args), true))

	mixed := stageRebuildArchitecture(t, true, false, "")
	mixed.publish(t, mixed.outlineRelations)
	bindRebuildCountFixture(srv, mixed, "")
	args["scope"] = "missing-scope"
	require.Equal(t, rebuildCountMixed, rebuildWireText(t, callToolFrame(t, srv, t.Context(), "analyze", args), true))
	args["required_capabilities"] = []string{"graph.contracts"}
	obj = rebuildWireJSON(t, srv, "analyze", args, true)
	require.Equal(t, "unsupported", obj["error_code"])
}

func TestRebuildMCPEdgeAuditLease(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 8, store_pebble.StageFileGraph, nil)
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	srv := rebuildFixtureServer(t, f, nil)
	srv.multiIndexer = newSharedWorkspaceServer(t, true).srv.multiIndexer
	bindRebuildCountFixture(srv, f, "shared-ws")
	args := map[string]any{"kind": "edge_audit", "format": "json"}
	obj := rebuildWireJSON(t, srv, "analyze", args, false)
	require.Equal(t, float64(5), obj["summary"].(map[string]any)["total_edges"])
	require.Equal(t, map[string]any{"ast_inferred": float64(2)}, obj["call_tiers"])
	require.Equal(t, "cross-repository links not included (deferred to b4)", obj["freshness"].(map[string]any)["coverage"])
	require.Equal(t, map[string]any{"status": "supported", "total_rows": float64(0)}, obj["graph_integrity"].(map[string]any)["persisted"])
	args["repo"] = "repo-b"
	obj = rebuildWireJSON(t, srv, "analyze", args, false)
	require.Equal(t, float64(0), obj["summary"].(map[string]any)["total_edges"])
	require.Equal(t, map[string]any{}, obj["call_tiers"])
	require.Equal(t, map[string]any{"status": "supported", "total_rows": float64(0)}, obj["graph_integrity"].(map[string]any)["persisted"])
	require.Equal(t, "cross-repository links not included (deferred to b4)", obj["freshness"].(map[string]any)["coverage"])
}

func TestRebuildMCPEdgeAuditIntegrityReadError(t *testing.T) {
	f := stageRebuildArchitecture(t, false, false, "")
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	path := filepath.Join(t.TempDir(), "audit-head")
	require.NoError(t, f.head.Checkpoint(path))

	func() {
		// Alter only a private checkpoint. Keep the decodable payload and
		// change the primary key's identity suffix, not its source prefix.
		filter := bloom.FilterPolicy(10)
		db, err := pebble.Open(path, &pebble.Options{Filters: map[string]pebble.FilterPolicy{filter.Name(): filter}})
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		// Primary outgoing edge family, from store_pebble/keys.go.
		it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte{'E', 1}, UpperBound: []byte{'E', 2}})
		require.NoError(t, err)
		defer func() { require.NoError(t, it.Close()) }()
		require.True(t, it.First())
		key := bytes.Clone(it.Key())
		raw, err := it.ValueAndErr()
		require.NoError(t, err)
		value := bytes.Clone(raw)
		require.False(t, it.Next(), "fixture must have one materialized primary edge")
		require.NoError(t, it.Error())
		wrongKey := bytes.Clone(key)
		wrongKey[len(wrongKey)-1] ^= 1
		batch := db.NewBatch()
		defer func() { require.NoError(t, batch.Close()) }()
		require.NoError(t, batch.Delete(key, nil))
		require.NoError(t, batch.Set(wrongKey, value, nil))
		require.NoError(t, batch.Commit(pebble.Sync))
	}()

	head, err := store_pebble.OpenHead(path, rebuildTestIncarnation, f.profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	snap := head.OpenSnapshot()
	edges := snap.AllEdges()
	require.Len(t, edges, 1)
	require.Equal(t, graph.EdgeCalls, edges[0].Kind)
	require.NoError(t, snap.ReadError())
	require.NoError(t, snap.Close())

	srv := rebuildFixtureServer(t, f, nil)
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{Snapshot: head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
	}
	args := map[string]any{"kind": "edge_audit", "format": "json"}
	obj := rebuildWireJSON(t, srv, "analyze", args, true) // mutant: swallow integrity error
	require.Equal(t, "read_error", obj["error_code"])
	require.Contains(t, obj["message"], "structural audit edge differs from its key")
	require.NotContains(t, obj, "summary")
	require.NotContains(t, obj, "graph_integrity")
}
