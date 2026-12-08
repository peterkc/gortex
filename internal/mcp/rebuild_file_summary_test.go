package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/query"
)

func TestRebuildFileSummaryReducerCounts(t *testing.T) {
	const file = "owned/counted.ts"
	const symbol = file + "::run"
	const importer = "owned/consumer.ts"
	nodes := []*graph.Node{
		{ID: file, Kind: graph.KindFile, Name: "counted.ts", FilePath: file, RepoPrefix: "owned"},
		{ID: symbol, Kind: graph.KindFunction, Name: "run", FilePath: file, RepoPrefix: "owned"},
		{ID: importer, Kind: graph.KindFile, Name: "consumer.ts", FilePath: importer, RepoPrefix: "owned"},
	}
	edges := []*graph.Edge{
		{From: file, To: symbol, Kind: graph.EdgeDefines, FilePath: file},
		{From: symbol, To: symbol, Kind: graph.EdgeReferences, FilePath: file, Line: 4},
		{From: symbol, To: symbol, Kind: graph.EdgeReferences, FilePath: file, Line: 8},
		{From: importer, To: file, Kind: graph.EdgeImports, FilePath: importer, Line: 1},
	}
	read := pinnedFileSummaryFixture(t, "owned", nodes, edges)
	rows, err := collectRebuildFileSummary(t.Context(), read, file, true)
	require.NoError(t, err)
	held := func(batches map[string][]*graph.Edge) int {
		total := 0
		for _, batch := range batches {
			total += len(batch)
		}
		return total
	}
	// Count Native's actual raw inputs before its deduplication. Duplicated
	// retained rows would be invisible to the final typed-edge count.
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	native := newNativeFileSummaryGraph(nodes, edges)
	nativeNodes := native.GetFileNodes(file)
	nativeIDs := fileSummaryIDs(nativeNodes)
	nativeHeld := [2]int{held(native.GetOutEdgesByNodeIDs(nativeIDs)), held(native.GetInEdgesByNodeIDs(nativeIDs))}
	require.Equal(t, [2]int{3, 4}, nativeHeld)
	require.Len(t, rows.nodes, len(nativeNodes))
	require.Equal(t, nativeHeld, [2]int{held(rows.outgoing), held(rows.incoming)}, "raw adjacency rows held at the Native reducer boundary")
	require.Len(t, rows.importers, 1)
	want, wantDeps := fileSummaryRows(native, file, true, false)
	got, deps, err := rebuildFileSummaryContext(t.Context(), read, file, true, false)
	require.NoError(t, err)
	require.Equal(t, want.TotalNodes, got.TotalNodes)
	require.Equal(t, want.TotalEdges, got.TotalEdges)
	require.Equal(t, 3, got.TotalEdges)
	require.Nil(t, got.Edges)
	require.Equal(t, wantDeps, deps)
}

func TestRebuildFileSummaryReducerD61FirstWinner(t *testing.T) {
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	const file = "owned/order.ts"
	const from = file + "::a"
	const to = file + "::b"
	const importer = "owned/consumer.ts"
	nodes := []*graph.Node{
		{ID: file, Kind: graph.KindFile, Name: "order.ts", FilePath: file, RepoPrefix: "owned"},
		{ID: from, Kind: graph.KindFunction, Name: "a", FilePath: file, RepoPrefix: "owned", StartLine: 2},
		{ID: to, Kind: graph.KindFunction, Name: "b", FilePath: file, RepoPrefix: "owned", StartLine: 30},
		{ID: importer, Kind: graph.KindFile, Name: "consumer.ts", FilePath: importer, RepoPrefix: "owned"},
	}
	late := &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: 20}
	early := &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: 10}
	imports := &graph.Edge{From: importer, To: file, Kind: graph.EdgeImports, FilePath: importer, Line: 1}
	renderInput := func(sg *query.SubGraph, deps []string) []byte {
		t.Helper()
		sg = stripNonDefinitionNodes(sg)
		data, err := json.Marshal(struct {
			Nodes      []*graph.Node `json:"nodes"`
			Edges      []*graph.Edge `json:"edges"`
			Dependents []string      `json:"dependents"`
		}{sg.Nodes, sg.Edges, deps})
		require.NoError(t, err)
		return data
	}
	for _, duplicate := range []bool{false, true} {
		name := "non_tie"
		if duplicate {
			name = "summary_first_winner"
		}
		t.Run(name, func(t *testing.T) {
			inserted, forced := []*graph.Edge{early, imports}, []*graph.Edge{early, imports}
			if duplicate {
				inserted = []*graph.Edge{late, early, imports}
				forced = []*graph.Edge{early, late, imports}
			}
			read := pinnedFileSummaryFixture(t, "owned", nodes, inserted)
			native, nativeDeps := fileSummaryRows(newNativeFileSummaryGraph(nodes, forced), file, false, true)
			got, deps, err := rebuildFileSummaryContext(t.Context(), read, file, false, true)
			require.NoError(t, err)
			require.Equal(t, []string{importer}, deps)
			require.Equal(t, native.TotalEdges, got.TotalEdges)
			require.Equal(t, renderInput(native, nativeDeps), renderInput(got, deps), "forced-order Native render-input parity")
			kept := stripNonDefinitionNodes(got).Edges
			require.Len(t, kept, 1)
			require.Equal(t, 10, kept[0].Line, "summary first winner must be visible with both definitions kept")
			if duplicate {
				opposite, oppositeDeps := fileSummaryRows(newNativeFileSummaryGraph(nodes, inserted), file, false, true)
				require.Equal(t, 20, stripNonDefinitionNodes(opposite).Edges[0].Line)
				require.NotEqual(t, renderInput(native, nativeDeps), renderInput(opposite, oppositeDeps), "opposite edge order is observable")
			}
		})
	}
}

func TestRebuildFileSummaryCollectorRefusesWrongOwnerAndCancellation(t *testing.T) {
	const file = "owned/rejected.ts"
	const importer = "foreign/consumer.ts"
	read := pinnedFileSummaryFixture(t, "owned", []*graph.Node{
		{ID: file, Kind: graph.KindFile, Name: "rejected.ts", FilePath: file, RepoPrefix: "owned"},
		{ID: importer, Kind: graph.KindFile, Name: "consumer.ts", FilePath: importer, RepoPrefix: "foreign"},
	}, []*graph.Edge{{From: importer, To: file, Kind: graph.EdgeImports, FilePath: importer, Line: 2}})
	got, deps, err := rebuildFileSummaryContext(t.Context(), read, file, false, true)
	require.ErrorContains(t, err, "different identity or owner")
	require.Nil(t, got)
	require.Nil(t, deps)

	other := *read
	other.checkout.RepoPrefix = ""
	got, deps, err = rebuildFileSummaryContext(t.Context(), &other, file, false, true)
	require.NoError(t, err)
	require.Empty(t, got.Nodes, "the empty owner must not find a named owner's file")
	require.Empty(t, deps)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, deps, err = rebuildFileSummaryContext(ctx, read, file, false, true)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
	require.Nil(t, deps)
}

func pinnedFileSummaryFixture(t *testing.T, owner string, nodes []*graph.Node, edges []*graph.Edge) *rebuildRead {
	t.Helper()
	build, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "summary"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, build.Close()) })
	build.AddBatch(nodes, edges)
	require.NoError(t, build.Publish(t.Context()))
	snap, err := build.OpenSnapshot()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	return &rebuildRead{snapshot: snap, checkout: RebuildSnapshotPin{RepoPrefix: owner}}
}

func newNativeFileSummaryGraph(nodes []*graph.Node, edges []*graph.Edge) *graph.Graph {
	native := graph.New()
	for _, n := range nodes {
		row := *n
		native.AddNode(&row)
	}
	for _, e := range edges {
		row := *e
		native.AddEdge(&row)
	}
	return native
}
