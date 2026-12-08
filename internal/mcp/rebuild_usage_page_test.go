package mcp

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"weak"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

type rebuildUsageTestNodes map[string]*graph.Node

func (g rebuildUsageTestNodes) GetNode(id string) *graph.Node { return g[id] }

func TestRebuildUsagePageNativeCut(t *testing.T) {
	canonical := &graph.Node{ID: "canonical"}
	from := &graph.Node{ID: "from"}
	orphan := &graph.Node{ID: "orphan"}
	target := &graph.Node{ID: "target"}
	winner := &graph.Node{ID: "winner"}
	nodes := []*graph.Node{canonical, from, orphan, target, winner}
	weakRow := &graph.Edge{From: orphan.ID, To: target.ID, Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched}
	tied := graph.Edge{From: from.ID, To: target.ID, Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved, Line: 1}
	first, second, third := tied, tied, tied
	first.Context, second.Context, third.Context = "first", "second", "third"
	strong := &graph.Edge{From: winner.ID, To: canonical.ID, Kind: graph.EdgeReferences, Origin: graph.OriginLSPResolved}
	edges := []*graph.Edge{weakRow, &first, &second, weakRow, weakRow, &third, weakRow, strong, weakRow}
	lookup := rebuildUsageTestNodes{from.ID: from, orphan.ID: orphan, winner.ID: winner}
	scanEdges := func(yield func(*graph.Edge, *graph.Node) error) error {
		for _, e := range edges {
			if err := yield(e, lookup.GetNode(e.From)); err != nil {
				return err
			}
		}
		return nil
	}
	scanNodes := func(yield func(*graph.Node) error) error {
		for _, n := range nodes {
			if err := yield(n); err != nil {
				return err
			}
		}
		return nil
	}

	for _, tc := range []struct {
		name          string
		limit         int
		baseTruncated bool
	}{
		{name: "overflow_stable_across_batches", limit: 2},
		{name: "exact_fit_is_not_sorted", limit: len(edges)},
		{name: "below_cap_preserves_stage_truncation", limit: len(edges) + 1, baseTruncated: true},
		{name: "uncapped", limit: 0},
		{name: "negative_is_uncapped", limit: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const baseNodes, baseEdges = 17, 21
			got, weakOnly, err := rebuildUsagePage(t.Context(), target.ID, tc.limit, baseNodes, baseEdges, tc.baseTruncated, lookup, scanEdges, scanNodes)
			require.NoError(t, err)
			require.False(t, weakOnly)
			want := &query.SubGraph{Nodes: slices.Clone(nodes), Edges: slices.Clone(edges), TotalNodes: baseNodes, TotalEdges: baseEdges, Truncated: tc.baseTruncated}
			want.UsageSummary = query.UsageSummaryOf(want, lookup)
			truncateUsageRows(want, tc.limit, target.ID)
			require.Equal(t, want, got)
			if tc.limit == 2 {
				require.Equal(t, []*graph.Node{canonical, from, target, winner}, got.Nodes)
				require.Same(t, strong, got.Edges[0])
				require.Same(t, &first, got.Edges[1], "the first Native occurrence wins the last page slot")
			}
		})
	}
}

func TestRebuildUsagePageRollupAcrossFileWindows(t *testing.T) {
	// Reverse order forces replacements, and each later pass sees duplicates
	// and a mix of paths above and below the previous window boundary.
	const distinct = 2*rebuildUsageFileWindow + 3
	child := &graph.Node{ID: "f#param", FilePath: "file/0000.go"}
	owner := &graph.Node{ID: "f", Meta: map[string]any{"is_test": true}}
	stamped := &graph.Node{ID: "stamped", Meta: map[string]any{"is_test": true}}
	pathTest := &graph.Node{ID: "path", FilePath: "src/x_test.go"}
	lookup := rebuildUsageTestNodes{owner.ID: owner}
	scan := func(yield func(*graph.Edge, *graph.Node) error) error {
		for i := distinct - 1; i >= 0; i-- {
			for range 2 {
				if err := yield(&graph.Edge{From: "missing", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched, FilePath: fmt.Sprintf("file/%04d.go", i)}, nil); err != nil {
					return err
				}
			}
		}
		// The edge path wins over the node path. Unknown is one bucket,
		// even when it comes from both a literal path and the fallback.
		for _, row := range []struct {
			file string
			from *graph.Node
		}{
			{"", child}, {"(unknown)", stamped}, {"", nil}, {"file/0001.go", pathTest},
		} {
			id := "missing"
			if row.from != nil {
				id = row.from.ID
			}
			if err := yield(&graph.Edge{From: id, To: "target", FilePath: row.file, Kind: graph.EdgeReferences, Origin: graph.OriginTextMatched}, row.from); err != nil {
				return err
			}
		}
		return yield(&graph.Edge{From: "missing", To: "target", FilePath: "(unknown)", Kind: graph.EdgeProvides, Origin: graph.OriginLSPResolved}, nil)
	}
	scanNodes := func(yield func(*graph.Node) error) error {
		for _, n := range []*graph.Node{child, pathTest, stamped, {ID: "target"}} {
			if err := yield(n); err != nil {
				return err
			}
		}
		return nil
	}
	for _, limit := range []int{1, 0} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			passes := 0
			got, weakOnly, err := rebuildUsagePage(t.Context(), "target", limit, 4, 2*distinct+5, false, lookup, func(yield func(*graph.Edge, *graph.Node) error) error {
				passes++
				return scan(yield)
			}, scanNodes)
			require.NoError(t, err)
			require.Equal(t, &query.UsageSummary{NRefs: 2*distinct + 5, NFiles: distinct + 1, NTestRefs: 3}, got.UsageSummary)
			require.True(t, weakOnly, "non-usage edges do not affect weak-usage evidence")
			if limit > 0 {
				require.Equal(t, 3, passes, "three distinct-file windows, no materialization replay")
				require.Len(t, got.Edges, 1)
				require.Equal(t, graph.EdgeProvides, got.Edges[0].Kind)
			} else {
				require.Equal(t, 4, passes, "three windows plus final materialization")
				require.Len(t, got.Edges, 2*distinct+5)
			}
		})
	}
}

func TestRebuildUsagePageWeakEvidenceUsesAllSurvivors(t *testing.T) {
	weakRow := &graph.Edge{From: "missing", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginLSPResolved, Meta: map[string]any{graph.MetaSpeculative: true}}
	strong := &graph.Edge{From: "missing", To: "target", Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved}
	got, weakOnly, err := rebuildUsagePage(t.Context(), "target", 1, 0, 2, false, nil,
		func(yield func(*graph.Edge, *graph.Node) error) error {
			if err := yield(weakRow, nil); err != nil {
				return err
			}
			return yield(strong, nil)
		}, func(func(*graph.Node) error) error { return nil })
	require.NoError(t, err)
	require.Equal(t, []*graph.Edge{weakRow}, got.Edges)
	require.True(t, graph.WeakUsageEvidenceOnly(got.Edges), "fixture must distinguish the page from all surviving edges")
	require.False(t, weakOnly)
}

func TestRebuildUsagePageDoesNotCollectFirst(t *testing.T) {
	// CollectFirst mutant: materialize all edges during the first scan and
	// keep them for the reply or subsequent pagination. The weak reference
	// exposes the retained edge while that scan is still active.
	probeEdge := func(yield func(*graph.Edge, *graph.Node) error) (weak.Pointer[graph.Edge], error) {
		e := &graph.Edge{Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched, From: "orphan", To: "target"}
		return weak.Make(e), yield(e, nil)
	}
	probeNode := func(yield func(*graph.Node) error) (weak.Pointer[graph.Node], error) {
		n := &graph.Node{ID: "orphan"}
		return weak.Make(n), yield(n)
	}
	for _, limit := range []int{1, 0} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			passes := 0
			got, _, err := rebuildUsagePage(t.Context(), "target", limit, 2, 5, false, nil, func(yield func(*graph.Edge, *graph.Node) error) error {
				passes++
				probe, err := probeEdge(yield)
				if err != nil {
					return err
				}
				for i := range 4 {
					if err := yield(&graph.Edge{Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved, To: "target", Line: i + 1}, nil); err != nil {
						return err
					}
				}
				if passes == 1 {
					runtime.GC()
					if probe.Value() != nil {
						return errors.New("CollectFirst: discarded or not-yet-materialized edge retained during the first scan")
					}
				}
				return nil
			}, func(yield func(*graph.Node) error) error {
				probe, err := probeNode(yield)
				if err != nil {
					return err
				}
				if limit > 0 {
					runtime.GC()
					if probe.Value() != nil {
						return errors.New("CollectFirst: off-page node retained during the node scan")
					}
				}
				return yield(&graph.Node{ID: "target"})
			})
			require.NoError(t, err)
			if limit > 0 {
				require.Len(t, got.Edges, 1)
				require.Len(t, got.Nodes, 1)
			} else {
				require.Len(t, got.Edges, 5)
				require.Len(t, got.Nodes, 2)
			}
		})
	}
}

func TestRebuildUsagePageRejectsPartialResult(t *testing.T) {
	t.Run("file_window_replay_error", func(t *testing.T) {
		readErr := errors.New("second window failed")
		passes := 0
		got, _, err := rebuildUsagePage(t.Context(), "target", 1, 0, 0, false, nil, func(yield func(*graph.Edge, *graph.Node) error) error {
			passes++
			if passes > 1 {
				return readErr
			}
			for i := range rebuildUsageFileWindow + 1 {
				if err := yield(&graph.Edge{FilePath: fmt.Sprintf("%d.go", i)}, nil); err != nil {
					return err
				}
			}
			return nil
		}, func(func(*graph.Node) error) error {
			t.Fatal("node scan after failed edge replay")
			return nil
		})
		require.ErrorIs(t, err, readErr)
		require.Nil(t, got)
	})
	t.Run("cancel_during_node_scan", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		got, weakOnly, err := rebuildUsagePage(ctx, "target", 0, 1, 0, false, nil,
			func(func(*graph.Edge, *graph.Node) error) error { return nil }, func(yield func(*graph.Node) error) error {
				if err := yield(&graph.Node{ID: "orphan"}); err != nil {
					return err
				}
				cancel()
				return yield(&graph.Node{ID: "target"})
			})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, got)
		require.False(t, weakOnly)
	})
}
