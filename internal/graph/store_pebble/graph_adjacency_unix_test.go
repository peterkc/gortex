//go:build darwin || linux

package store_pebble

import (
	"cmp"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestAdjacencyAndIncomingCountsMatchSQLiteAfterEviction(t *testing.T) {
	c := newCatalog(t)
	_, native := copyDestination(t, c, "adjacency")
	sqlite, err := store_sqlite.Open(filepath.Join(t.TempDir(), "sqlite"))
	checkContract(t, err)
	defer func() { checkContract(t, sqlite.Close()) }()
	for _, s := range []graph.Store{native, sqlite} {
		s.AddBatch([]*graph.Node{{ID: "R:a", Kind: graph.KindFunction, FilePath: "R/a", RepoPrefix: "R"}, {ID: "R:b", Kind: graph.KindMethod, FilePath: "R/b", RepoPrefix: "R"}, {ID: "S:c", Kind: graph.KindType, FilePath: "S/c", RepoPrefix: "S"}}, []*graph.Edge{
			{From: "R:a", To: "R:b", Kind: graph.EdgeCalls, Line: 1}, {From: "R:a", To: "R:b", Kind: graph.EdgeCalls, Line: 2},
			{From: "R:a", To: "R:a", Kind: graph.EdgeReferences}, {From: "R:a", To: "S:c", Kind: graph.EdgeCalls},
			{From: "R:a", To: "external::x", Kind: graph.EdgeCalls}, {From: "external::y", To: "R:b", Kind: graph.EdgeReferences},
		})
	}
	for phase := range 2 {
		for _, ids := range [][]string{nil, {""}, {"R:a", "R:b", "S:c", "external::x", "external::y", "missing", "R:a"}} {
			if !reflect.DeepEqual(native.InDegreeForNodes(ids), sqlite.InDegreeForNodes(ids)) {
				t.Fatal("incoming counts differ", phase, ids)
			}
		}
		for _, kinds := range [][]graph.EdgeKind{nil, {""}, {graph.EdgeCalls, graph.EdgeReferences, graph.EdgeCalls}, {"missing"}} {
			for _, nodes := range [][]graph.NodeKind{nil, {""}, {graph.KindFunction, graph.KindMethod, graph.KindFunction}, {graph.KindType}} {
				got, want := slices.Collect(native.EdgeAdjacencyForKinds(kinds, nodes)), slices.Collect(sqlite.EdgeAdjacencyForKinds(kinds, nodes))
				compare := func(a, b [2]string) int {
					if n := cmp.Compare(a[0], b[0]); n != 0 {
						return n
					}
					return cmp.Compare(a[1], b[1])
				}
				slices.SortFunc(got, compare)
				slices.SortFunc(want, compare)
				if !reflect.DeepEqual(got, want) {
					t.Fatal("adjacency differs", phase, kinds, nodes, got, want)
				}
			}
		}
		edges := []graph.EdgeKind{graph.EdgeCalls}
		nodes := []graph.NodeKind{graph.KindFunction, graph.KindMethod}
		seq := native.EdgeAdjacencyForKinds(edges, nodes)
		edges[0] = "changed"
		nodes[0] = "changed"
		count := 0
		for range seq {
			count++
			break
		}
		if phase == 0 && count != 1 {
			t.Fatal("iterator retained caller input")
		}
		if phase == 0 && len(slices.Collect(seq)) != 2 {
			t.Fatal("iterator did not restart after early stop")
		}
		for _, s := range []graph.Store{native, sqlite} {
			s.EvictFile("R/a")
		}
	}
}
