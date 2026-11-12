//go:build darwin || linux

package store_pebble

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestIndexedKindsAndDegreesMatchSQLiteAfterMutation(t *testing.T) {
	c := newCatalog(t)
	_, native := copyDestination(t, c, "aggregates")
	sqlite, err := store_sqlite.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, sqlite.Close()) })
	for _, s := range []graph.Store{native, sqlite} {
		s.AddBatch([]*graph.Node{{ID: "R:z", Kind: graph.KindFunction, RepoPrefix: "R", FilePath: "R/a"}, {ID: "R:a", Kind: graph.KindMethod, RepoPrefix: "R", FilePath: "R/b"}, {ID: "R:zero", Kind: graph.KindFunction, RepoPrefix: "R"}}, []*graph.Edge{{From: "R:z", To: "R:a", Kind: graph.EdgeCalls}, {From: "R:z", To: "R:z", Kind: graph.EdgeCalls}, {From: "external::x", To: "R:a", Kind: graph.EdgeReferences}, {From: "R:z", To: "external::y", Kind: graph.EdgeImports}})
	}
	for phase := range 2 {
		for _, kinds := range [][]graph.NodeKind{nil, {""}, {graph.KindFunction, graph.KindMethod, graph.KindFunction}, {"missing"}} {
			if !reflect.DeepEqual(native.NodesByKinds(kinds), sqlite.NodesByKinds(kinds)) {
				t.Fatal("nodes differ", phase, kinds)
			}
			if !reflect.DeepEqual(native.NodeIDsByKinds(kinds), sqlite.NodeIDsByKinds(kinds)) {
				t.Fatal("IDs differ", phase, kinds)
			}
		}
		for _, kinds := range [][]graph.EdgeKind{nil, {graph.EdgeCalls, graph.EdgeReferences, graph.EdgeCalls}, {"missing"}} {
			if !reflect.DeepEqual(slices.Collect(native.EdgesByKinds(kinds)), slices.Collect(sqlite.EdgesByKinds(kinds))) {
				t.Fatal("edges differ", phase, kinds)
			}
			if !reflect.DeepEqual(native.InEdgeCountsByKind(kinds), sqlite.InEdgeCountsByKind(kinds)) {
				t.Fatal("incoming counts differ", phase, kinds)
			}
			for _, ids := range [][]string{nil, {"R:a", "R:z", "R:zero", "R:a", "missing", "external::x", ""}} {
				if !reflect.DeepEqual(native.NodeDegreeCounts(ids, kinds), sqlite.NodeDegreeCounts(ids, kinds)) {
					t.Fatal("degrees differ", phase, ids, kinds)
				}
				if !reflect.DeepEqual(native.NodeFanCounts(ids, kinds, []graph.EdgeKind{graph.EdgeCalls}), sqlite.NodeFanCounts(ids, kinds, []graph.EdgeKind{graph.EdgeCalls})) {
					t.Fatal("fan counts differ", phase, ids, kinds)
				}
			}
		}
		if !reflect.DeepEqual(native.EdgeKindCounts(), sqlite.EdgeKindCounts()) {
			t.Fatal("kind counts differ")
		}
		for _, s := range []graph.Store{native, sqlite} {
			s.EvictFile("R/a")
		}
	}
	if c.primary.NodeCount() != 0 {
		t.Fatal("aggregates touched primary")
	}
}
