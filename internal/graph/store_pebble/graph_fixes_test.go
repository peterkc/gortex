package store_pebble

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

func TestEdgeDeletionUsesOnlyPointTombstones(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprint(owned), func(t *testing.T) {
			s := newBase(t)
			e := &graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls}
			if owned {
				if err := s.addCanonicalEdges([]edgeContribution{{e, "one"}, {e, "two"}}); err != nil {
					t.Fatal(err)
				}
			} else {
				s.AddEdge(e)
			}
			if err := s.write(func(w *baseWrite) error {
				eid, err := w.lookupEdge(e)
				if err != nil {
					return err
				}
				if err := w.deleteEdge(eid, e); err != nil {
					return err
				}
				reader := w.b.Reader()
				for {
					kind, _, _, ok, err := reader.Next()
					if err != nil {
						return err
					}
					if !ok {
						break
					}
					if kind == pebble.InternalKeyKindRangeDelete {
						t.Error("edge deletion emitted a range tombstone")
					}
				}
				owners, err := w.owners(eid)
				if len(owners) != 0 {
					t.Errorf("owners remain: %v", owners)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if s.EdgeCount() != 0 {
				t.Fatal("edge remains")
			}
		})
	}
}

func TestFileEvictionPreservesSurvivingEndpoints(t *testing.T) {
	s := newBase(t)
	s.AddBatch([]*graph.Node{{ID: "a", FilePath: "a.go"}, {ID: "b", FilePath: "b.go"}}, []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeCalls, FilePath: "record.go"}})
	if n, e := s.EvictFile("record.go"); n != 0 || e != 0 || s.EdgeCount() != 1 {
		t.Fatalf("record-only eviction = %d,%d", n, e)
	}
	if n, e := s.EvictFile("a.go"); n != 1 || e != 1 || s.GetNode("b") == nil {
		t.Fatalf("endpoint eviction = %d,%d", n, e)
	}
}

func TestFileEvictionRetainsLiveContractOwners(t *testing.T) {
	for _, backed := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("backed=%t/reverse=%t", backed, reverse), func(t *testing.T) {
				s := newBase(t)
				canonical := &graph.Node{ID: "contract", Kind: graph.KindContract, FilePath: "a.go", Meta: map[string]any{"contract_owner_record": backed, "payload": "keep"}}
				nodes := []*graph.Node{{ID: "a", FilePath: "a.go", RepoPrefix: "R"}, {ID: "b", FilePath: "b.go", RepoPrefix: "S"}, canonical}
				edges := []*graph.Edge{{From: "a", To: "contract", Kind: graph.EdgeProvides, FilePath: "a.go"}, {From: "b", To: "contract", Kind: graph.EdgeConsumes, FilePath: "b.go", Meta: map[string]any{"contract_owner_repo_prefix": "S"}}}
				if reverse {
					slices.Reverse(nodes)
					slices.Reverse(edges)
				}
				s.AddBatch(nodes, edges)
				if n, e := s.EvictFile("a.go"); n != 1 || e != 1 {
					t.Fatalf("first eviction=%d,%d", n, e)
				}
				current := s.GetNode("contract")
				if current == nil || current.Meta["payload"] != "keep" || len(s.GetOutEdges("b")) != 1 {
					t.Fatal("live owner or canonical lost")
				}
				if !backed && current.Meta["contract_owner_removed"] != true {
					t.Fatal("removed legacy scalar still live")
				}
				if backed && current.Meta["contract_owner_removed"] == true {
					t.Fatal("owner-backed scalar was changed")
				}
				if n, e := s.EvictFile("b.go"); n != 2 || e != 1 {
					t.Fatalf("last eviction=%d,%d", n, e)
				}
				if s.GetNode("contract") != nil {
					t.Fatal("off-file orphan retained")
				}
			})
		}
	}
}

func TestFileEvictionContractClosureAndOwnerScope(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			s := newBase(t)
			s.AddBatch([]*graph.Node{{ID: "a", FilePath: "a.go"}, {ID: "b", Kind: graph.KindContract, FilePath: "b.go", Meta: map[string]any{"contract_owner_record": true}}, {ID: "c", Kind: graph.KindContract, FilePath: "c.go", Meta: map[string]any{"contract_owner_record": !legacy}}}, []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeProvides, FilePath: "a.go"}, {From: "b", To: "c", Kind: graph.EdgeProvides, FilePath: "b.go"}})
			s.EvictFile("a.go")
			if s.GetNode("b") != nil || (s.GetNode("c") != nil) != legacy {
				t.Fatal("ownership closure or outside legacy retention differs")
			}
		})
	}
	for _, repo := range []any{42, "", "wrong"} {
		t.Run(fmt.Sprintf("repo=%v", repo), func(t *testing.T) {
			s := newBase(t)
			s.AddBatch([]*graph.Node{{ID: "a", FilePath: "a.go"}, {ID: "b", FilePath: "b.go", RepoPrefix: "S"}, {ID: "c", Kind: graph.KindContract, FilePath: "a.go", Meta: map[string]any{"contract_owner_record": true}}}, []*graph.Edge{{From: "a", To: "c", Kind: graph.EdgeProvides, FilePath: "a.go"}, {From: "b", To: "c", Kind: graph.EdgeProvides, FilePath: "b.go", Meta: map[string]any{"contract_owner_repo_prefix": repo}}})
			s.EvictFile("a.go")
			_, nonString := repo.(int)
			if (s.GetNode("c") != nil) != nonString {
				t.Fatal("explicit owner repository was not authoritative")
			}
		})
	}
}

func TestAdjacencyUsesDeclaredDurableOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "base")
	s, err := openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []*graph.Edge{{From: "a", To: "z", Kind: graph.EdgeReferences, Line: 20}, {From: "a", To: "b", Kind: graph.EdgeCalls, Line: 30}, {From: "a", To: "b", Kind: graph.EdgeCalls, Line: 10}, {From: "c", To: "b", Kind: graph.EdgeCalls, Line: 5}} {
		s.AddEdge(e)
	}
	check := func() {
		t.Helper()
		out := s.GetOutEdgesByNodeIDs([]string{"a", "a"})["a"]
		var lines []int
		for _, e := range out {
			lines = append(lines, e.Line)
		}
		if !slices.Equal(lines, []int{10, 20, 30}) {
			t.Fatalf("out order=%v", lines)
		}
		in := s.GetInEdgesByNodeIDs([]string{"b"})["b"]
		lines = nil
		for _, e := range in {
			lines = append(lines, e.Line)
		}
		if !slices.Equal(lines, []int{30, 10, 5}) {
			t.Fatalf("in insertion order within kind=%v", lines)
		}
	}
	check()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check()
}

func TestEmptyQualifiedNameAndLanguageAreAbsent(t *testing.T) {
	s := newBase(t)
	s.AddBatch([]*graph.Node{{ID: "empty", RepoPrefix: "R"}, {ID: "known", QualName: "pkg.known", Language: "go", RepoPrefix: "R"}, {ID: "standalone", Language: "go"}}, nil)
	if s.GetNodeByQualName("") != nil || s.GetNodesByLanguage("") != nil || s.GetRepoNodesByLanguage("R", "") != nil {
		t.Fatal("empty lookup returned nodes")
	}
	if s.GetNodeByQualName("pkg.known") == nil {
		t.Fatal("nonempty lookup lost")
	}
	wantIDs(t, s.GetRepoNodesByLanguage("", "go"), "standalone")
}

func TestFileEvictionPrunesOnlyIncidentRemovedOwnerRecords(t *testing.T) {
	for _, touched := range []bool{false, true} {
		t.Run(fmt.Sprint(touched), func(t *testing.T) {
			s := newBase(t)
			path := "c.go"
			if touched {
				path = "a.go"
			}
			s.AddBatch([]*graph.Node{{ID: "a", FilePath: "a.go"}, {ID: "b", FilePath: "b.go"}, {ID: "c", FilePath: "c.go"}, {ID: "contract", Kind: graph.KindContract, FilePath: path, Meta: map[string]any{"contract_owner_record": true}}}, []*graph.Edge{{From: "b", To: "contract", Kind: graph.EdgeProvides, FilePath: "a.go"}, {From: "c", To: "contract", Kind: graph.EdgeHandlesRoute, FilePath: "c.go"}})
			s.EvictFile("a.go")
			if s.GetNode("contract") == nil || len(s.GetOutEdges("c")) != 1 {
				t.Fatal("live canonical or other owner lost")
			}
			want := 1
			if touched {
				want = 0
			}
			if len(s.GetOutEdges("b")) != want {
				t.Fatal("file-only owner outside the original frontier was removed, or incident removed owner survived")
			}
		})
	}
}
