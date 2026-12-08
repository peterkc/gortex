package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func testRebuildUsageNodeScan(nodes ...*graph.Node) rebuildUsageScan {
	return func(yield func(*graph.Edge, *graph.Node) error) error {
		for _, n := range nodes {
			if err := yield(nil, n); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestRebuildUsageNodesOrder(t *testing.T) {
	// Given reverse-ordered rows with duplicates and nil sources, plus enough
	// cross-leg overlap to empty entire delegate windows, emit every direct ID
	// before the delegate-only IDs, even when they sort before later direct IDs.
	const shared = 600
	seed := &graph.Node{ID: "0000"}
	delegateSeed := &graph.Node{ID: "0550-extra"}
	delegateOnly := &graph.Node{ID: "0551-extra"}
	direct := []*graph.Node{nil}
	want := []*graph.Node{seed}
	for i := 1; i <= shared; i++ {
		want = append(want, &graph.Node{ID: fmt.Sprintf("%04d", i)})
	}
	for i := shared; i > 0; i-- {
		direct = append(direct, want[i], want[i])
	}
	delegate := append(slices.Clone(direct), &graph.Node{ID: seed.ID}, delegateOnly)
	want = append(want, delegateSeed, delegateOnly)
	seq := rebuildUsageNodes(context.Background(), seed, testRebuildUsageNodeScan(direct...), delegateSeed, testRebuildUsageNodeScan(delegate...))
	for range 2 {
		var got []*graph.Node
		err := seq(func(n *graph.Node) error {
			got = append(got, n)
			return nil
		})
		if err != nil || len(got) != len(want) {
			t.Fatalf("visited %d nodes, want %d; error = %v", len(got), len(want), err)
		}
		for i, n := range got {
			if n != want[i] {
				t.Fatalf("node %d = %q, want %q from the expected leg", i, n.ID, want[i].ID)
			}
		}
	}
}

func TestRebuildUsageNodesStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := errors.New("stop visiting nodes")
	for _, tc := range []struct {
		name  string
		visit func() error
		want  error
	}{
		{"visitor error", func() error { return stop }, stop},
		{"cancellation", func() error { cancel(); return nil }, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			direct := testRebuildUsageNodeScan(&graph.Node{ID: "b"}, &graph.Node{ID: "a"})
			delegate := func(func(*graph.Edge, *graph.Node) error) error {
				t.Fatal("scanned delegate after stop")
				return nil
			}
			seq := rebuildUsageNodes(ctx, nil, direct, nil, delegate)
			visits := 0
			err := seq(func(*graph.Node) error {
				visits++
				return tc.visit()
			})
			if err != tc.want || visits != 1 {
				t.Fatalf("error = %v, visited %d nodes; want %v and one visit", err, visits, tc.want)
			}
		})
	}
}
