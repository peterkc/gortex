//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRepoNodesLightPreservesOnlyPromotedStructuralMetadata(t *testing.T) {
	native := newCatalog(t).primary
	sqlite, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, sqlite.Close()) })
	meta := map[string]any{"signature": "fn()", "visibility": "", "doc": "docs", "return_type": "int", "data_class": "symbol", "semantic_type": "T", "semantic_source": "compiler", "clone_sig": "sig", "entry_point_kind": "main", "external": false, "is_async": true, "is_static": false, "is_abstract": true, "is_exported": false, "entry_point": true, "updated_at": float64(42), "opaque": []string{"not light"}, "search_signature": "not light", "section_text": "not light"}
	for _, s := range []graph.Store{sqlite, native} {
		s.AddBatch([]*graph.Node{{ID: "r::a", Kind: graph.KindFunction, RepoPrefix: "r", FilePath: "r/a.go", Meta: meta}, {ID: "r::b", RepoPrefix: "r", Meta: map[string]any{"signature": 1, "external": "wrong", "updated_at": "wrong"}}, {ID: "s::decoy", RepoPrefix: "s"}}, nil)
	}
	want := sqlite.GetRepoNodesLight("r")
	if got := native.GetRepoNodesLight("r"); !reflect.DeepEqual(got, want) {
		t.Fatalf("light: got %#v want %#v", got, want)
	}
	if got := native.GetRepoNodesLight("missing"); len(got) != 0 {
		t.Fatal(got)
	}
	for _, n := range native.AllNodesLight() {
		if n.Meta != nil {
			t.Fatal("whole graph scan gained metadata")
		}
	}
	got := native.GetRepoNodesLight("r")
	got[0].Meta["doc"] = "changed"
	if !reflect.DeepEqual(native.GetRepoNodesLight("r"), want) {
		t.Fatal("read aliases stored metadata")
	}
	for _, s := range []graph.Store{sqlite, native} {
		s.AddNode(&graph.Node{ID: "r::a", RepoPrefix: "r", Meta: map[string]any{"doc": "updated", "clone_sig": "sig"}})
	}
	if !reflect.DeepEqual(native.GetRepoNodesLight("r"), sqlite.GetRepoNodesLight("r")) {
		a, _ := json.Marshal(native.GetRepoNodesLight("r"))
		b, _ := json.Marshal(sqlite.GetRepoNodesLight("r"))
		t.Fatalf("update differs %s %s", a, b)
	}
}

func TestBatchedFileEvictionMatchesSQLiteFrozenOwnershipFrontier(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "reverse"}[reverse], func(t *testing.T) {
			native := newCatalog(t).primary
			sqlite, err := store_sqlite.Open(filepath.Join(t.TempDir(), "s.sqlite"))
			checkContract(t, err)
			t.Cleanup(func() { checkContract(t, sqlite.Close()) })
			for _, s := range []graph.Store{sqlite, native} {
				s.AddBatch([]*graph.Node{
					{ID: "r::a", Kind: graph.KindFunction, RepoPrefix: "r", FilePath: "r/a"}, {ID: "r::b", Kind: graph.KindFunction, RepoPrefix: "r", FilePath: "r/b"},
					{ID: "r::shared", Kind: graph.KindContract, RepoPrefix: "r", FilePath: "r/a", Meta: map[string]any{"contract_owner_record": true}},
					{ID: "r::chain", Kind: graph.KindContract, RepoPrefix: "r", FilePath: "r/off", Meta: map[string]any{"contract_owner_record": true}},
					{ID: "s::owner", Kind: graph.KindFunction, RepoPrefix: "s", FilePath: "s/keep"},
					{ID: "r::retained", Kind: graph.KindContract, RepoPrefix: "r", FilePath: "r/b"},
				}, []*graph.Edge{
					{From: "r::a", To: "r::shared", Kind: graph.EdgeProvides, FilePath: "r/a"},
					{From: "r::b", To: "r::shared", Kind: graph.EdgeProvides, FilePath: "r/b"},
					{From: "r::shared", To: "r::chain", Kind: graph.EdgeProvides, FilePath: "r/off"},
					{From: "s::owner", To: "r::retained", Kind: graph.EdgeProvides, FilePath: "s/keep"},
					{From: "s::owner", To: "external::x", Kind: graph.EdgeCalls, FilePath: "r/a"},
				})
			}
			paths := []string{"r/a", "r/b", "r/a", "", "r/nested/../opaque"}
			if reverse {
				slices.Reverse(paths)
			}
			wn, we := sqlite.EvictFiles(paths)
			gn, ge := native.EvictFiles(paths)
			if gn != wn || ge != we {
				t.Fatalf("counts %d %d want %d %d", gn, ge, wn, we)
			}
			gnodes, wnodes := native.AllNodes(), sqlite.AllNodes()
			slices.SortFunc(gnodes, func(a, b *graph.Node) int { return strings.Compare(a.ID, b.ID) })
			slices.SortFunc(wnodes, func(a, b *graph.Node) int { return strings.Compare(a.ID, b.ID) })
			if !reflect.DeepEqual(gnodes, wnodes) || !reflect.DeepEqual(native.AllEdges(), sqlite.AllEdges()) {
				a, _ := json.Marshal(native.AllNodes())
				b, _ := json.Marshal(sqlite.AllNodes())
				c, _ := json.Marshal(native.AllEdges())
				d, _ := json.Marshal(sqlite.AllEdges())
				t.Fatalf("payload mismatch: %s %s edges %s %s", a, b, c, d)
			}
			if n, e := native.EvictFiles(paths); n != 0 || e != 0 {
				t.Fatal(n, e)
			}
			if n, e := native.EvictFiles([]string{""}); n != 0 || e != 0 {
				t.Fatal(n, e)
			}
		})
	}
}
