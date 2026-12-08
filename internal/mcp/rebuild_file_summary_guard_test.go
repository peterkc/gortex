package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_pebble/pebbletest"
)

func TestRebuildFileSummaryPhysicalRowLimit(t *testing.T) {
	const (
		file     = "repo/limit.ts"
		symbol   = file + "::run"
		importer = "repo/importer.ts"
	)
	// One file node, 32,767 physical call rows read in both directions,
	// and one incoming row on the detached file ID fill the 65,536-row
	// budget. The reducer sees only one typed incident. A real importer
	// then needs another node read; the collector cannot lend partial rows.
	const callRows = 32_767
	require.Equal(t, 65_536, graph.ContractProjectionRowLimit)
	require.Equal(t, graph.ContractProjectionRowLimit, 1+2*callRows+1)
	for _, tc := range []struct {
		name            string
		importerPresent bool
	}{
		{"exact_ceiling", false},
		{"uncached_importer_exceeds_ceiling", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []*graph.Node{{ID: symbol, Kind: graph.KindFunction, Name: "run", FilePath: file, RepoPrefix: "repo"}}
			if tc.importerPresent {
				nodes = append(nodes, &graph.Node{ID: importer, Kind: graph.KindFile, Name: "importer.ts", FilePath: importer, RepoPrefix: "repo"})
			}
			edges := make([]*graph.Edge, 0, callRows+1)
			for line := 1; line <= callRows; line++ {
				edges = append(edges, &graph.Edge{From: symbol, To: symbol, Kind: graph.EdgeCalls, FilePath: file, Line: line})
			}
			edges = append(edges, &graph.Edge{From: importer, To: file, Kind: graph.EdgeImports, FilePath: importer, Line: 1})
			read := pinnedFileSummaryFixture(t, "repo", nodes, edges)
			got, deps, err := rebuildFileSummaryContext(t.Context(), read, file, false, true)
			if tc.importerPresent {
				require.ErrorIs(t, err, graph.ErrContractProjectionLimit, "uncached importer must exceed the physical row budget")
				require.Nil(t, got)
				require.Nil(t, deps)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, got.TotalNodes)
			require.Equal(t, 1, got.TotalEdges)
			require.Equal(t, []string{importer}, deps)
		})
	}
}

func TestRebuildFileSummaryDetachedDependents(t *testing.T) {
	const file = "repo/target.ts"
	const importer = "repo/importer.ts"
	const symbol = file + "::run"
	read := pinnedFileSummaryFixture(t, "repo", []*graph.Node{
		{ID: symbol, Kind: graph.KindFunction, Name: "run", FilePath: file, RepoPrefix: "repo"},
		{ID: importer, Kind: graph.KindFile, Name: "importer.ts", FilePath: importer, RepoPrefix: "repo"},
	}, []*graph.Edge{
		{From: importer, To: file, Kind: graph.EdgeImports, FilePath: importer, Line: 1},
		{From: importer, To: file, Kind: graph.EdgeImports, FilePath: importer, Line: 2},
		{From: "repo/not-an-importer.ts", To: file, Kind: graph.EdgeReferences, FilePath: "repo/not-an-importer.ts", Line: 3},
	})
	got, deps, err := rebuildFileSummaryContext(t.Context(), read, file, false, true)
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalNodes)
	require.Equal(t, 0, got.TotalEdges, "detached file adjacency is for dependents only")
	require.Equal(t, []string{importer}, deps, "keep a real importer once and ignore non-import edges")
}

func TestRebuildMVPFileSummaryLateAdjacencyError(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	facts := summaryWireFacts()
	f := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	srv := usageWirePilotServer(t, f)
	args := map[string]any{"path": summaryWirePath, "format": "json", "max_bytes": 0}
	good := rebuildWireJSON(t, srv, "get_file_summary", args, false)
	require.Equal(t, float64(2), good["total_nodes"])
	require.Equal(t, float64(1), good["total_edges"])
	path := filepath.Join(t.TempDir(), "summary-head")
	require.NoError(t, f.head.Checkpoint(path))
	head, err := pebbletest.OpenHeadWithCorruptOutgoingEdgeKey(path, rebuildTestIncarnation, f.profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo"}).WithPilotAdmission(), nil
	}
	bad := rebuildWireJSON(t, srv, "get_file_summary", args, true)
	require.Equal(t, "read_error", bad["error_code"])
	require.Contains(t, bad["message"], "differs from its key")
	for _, key := range []string{"nodes", "edges", "total_nodes", "total_edges", "dependents", "etag"} {
		require.NotContains(t, bad, key, "checked read errors must not carry partial summary fields")
	}
}

func TestRebuildMVPFileSummaryStagePending(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	f := stageRebuildProfileAtPath(t, store_pebble.FullProfile, 5, store_pebble.StageFileGraph, nil, summaryWirePath)
	srv := usageWirePilotServer(t, f)
	args := map[string]any{"path": summaryWirePath, "format": "json", "max_bytes": 0}
	for _, want := range []string{"relations", "contracts"} {
		bad := rebuildWireJSON(t, srv, "get_file_summary", args, true)
		require.Equal(t, "stage_pending", bad["error_code"])
		require.Equal(t, want, bad["data"].(map[string]any)["need"])
		require.NotContains(t, bad, "nodes")
		if want == "relations" {
			f.publish(t, f.outlineRelations)
		}
	}
}
