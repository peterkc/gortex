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

func TestFileAggregatorsMatchSQLiteAcrossSelectionsAndEviction(t *testing.T) {
	c := newCatalog(t)
	_, native := copyDestination(t, c, "file-aggregates")
	sqlite, err := store_sqlite.Open(filepath.Join(t.TempDir(), "sqlite"))
	checkContract(t, err)
	defer func() { checkContract(t, sqlite.Close()) }()
	for _, s := range []graph.Store{native, sqlite} {
		s.AddBatch([]*graph.Node{
			{ID: "R:a", Name: "Same", Kind: graph.KindFunction, FilePath: "R/src.go", RepoPrefix: "R"},
			{ID: "R:b", Name: "Same", Kind: graph.KindMethod, FilePath: "R/src.go", RepoPrefix: "R"},
			{ID: "S:a", Name: "Same", Kind: graph.KindFunction, FilePath: "S/src.go", RepoPrefix: "S"},
			{ID: "R:target", Name: "Target", Kind: graph.KindType, FilePath: "R/lib.go", RepoPrefix: "R"},
			{ID: "R:target2", Name: "", Kind: graph.KindFunction, FilePath: "R/lib.go", RepoPrefix: "R"},
			{ID: "R/alias.go", Name: "Alias", Kind: graph.KindFile, RepoPrefix: "R"},
		}, []*graph.Edge{
			{From: "R:a", To: "R:target", Kind: graph.EdgeImports, Line: 1}, {From: "R:a", To: "R:target2", Kind: graph.EdgeImports, Line: 2},
			{From: "S:a", To: "R:target", Kind: graph.EdgeImports}, {From: "R:b", To: "R/alias.go", Kind: graph.EdgeImports},
			{From: "external::source", To: "R:target", Kind: graph.EdgeImports}, {From: "R:a", To: "external::target", Kind: graph.EdgeImports},
			{From: "R:a", To: "R:target", Kind: graph.EdgeCalls},
		})
	}
	for phase := range 2 {
		for _, files := range [][]string{nil, {""}, {"R/src.go", "S/src.go", "R/lib.go", "R/src.go", "missing", ""}} {
			for _, kinds := range [][]graph.NodeKind{nil, {""}, {graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindFunction}, {"missing"}} {
				if !reflect.DeepEqual(native.NodesInFilesByKind(files, kinds), sqlite.NodesInFilesByKind(files, kinds)) {
					t.Fatal("file nodes differ", phase, files, kinds)
				}
				if !reflect.DeepEqual(native.FileSymbolNamesByPaths(files, kinds), sqlite.FileSymbolNamesByPaths(files, kinds)) {
					t.Fatal("symbol names differ", phase, files, kinds)
				}
			}
		}
		for _, path := range []string{"", "missing", "R/lib.go", "R/alias.go"} {
			got, want := native.FileImporters(path), sqlite.FileImporters(path)
			compare := func(a, b graph.FileImporterRow) int {
				if n := cmp.Compare(a.FromFile, b.FromFile); n != 0 {
					return n
				}
				if n := cmp.Compare(a.FromID, b.FromID); n != 0 {
					return n
				}
				return cmp.Compare(a.FromName, b.FromName)
			}
			slices.SortFunc(got, compare)
			slices.SortFunc(want, compare)
			if !reflect.DeepEqual(got, want) {
				t.Fatal("importers differ", phase, path, got, want)
			}
		}
		for _, scope := range [][]string{nil, {}, {""}, {"R:target", "R:target2", "R/alias.go", "R:target", "missing"}} {
			got, want := native.FileImportCounts(scope), sqlite.FileImportCounts(scope)
			compare := func(a, b graph.FileImportCountRow) int { return cmp.Compare(a.FilePath, b.FilePath) }
			slices.SortFunc(got, compare)
			slices.SortFunc(want, compare)
			if !reflect.DeepEqual(got, want) {
				t.Fatal("file import counts differ", phase, scope, got, want)
			}
		}
		for _, s := range []graph.Store{native, sqlite} {
			s.EvictFile("R/src.go")
		}
	}
	if c.primary.NodeCount() != 0 {
		t.Fatal("file projections escaped generation")
	}
}
