package store_pebble

import (
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestFileEvictionReceiptKeepsExactResolutionFrontier(t *testing.T) {
	s := newBase(t)
	doomed := node("R:a", "A", "a.go", "R", "go", graph.KindFunction)
	caller := node("R:b", "B", "b.go", "R", "go", graph.KindFunction)
	pkg := node("R:pkg", "pkg", "a.go", "R", "go", graph.KindPackage)
	pkg.QualName = "module/pkg"
	file := node("R:file", "a.go", "a.go", "R", "go", graph.KindFile)
	file.QualName = ""
	e := edge(caller.ID, doomed.ID)
	e.CrossRepo = false
	e.Kind = graph.EdgeContains
	e.FilePath = "b.go"
	s.AddBatch([]*graph.Node{doomed, caller, pkg, file}, []*graph.Edge{e})
	token := s.BeginMutationReceipt()
	nodes, edges := s.EvictFile("a.go")
	got := s.EndMutationReceipt(token)
	if nodes != 3 || edges != 1 {
		t.Fatalf("eviction=%d,%d", nodes, edges)
	}
	if !got.Complete || !got.ResolutionRelevant || !slices.Equal(got.ChangedFiles, []string{"a.go"}) || !slices.Equal(got.DefinitionFiles, []string{"a.go"}) || !slices.Equal(got.TargetIDs, []string{"R:a", "R:file", "R:pkg"}) || !slices.Equal(got.EvictedNames, []string{"A", "import::module/pkg", "import::pkg", "pkg.A"}) {
		t.Fatalf("exact eviction receipt=%+v", got)
	}
	if s.GetNode(caller.ID) == nil {
		t.Fatal("file eviction removed surviving caller")
	}
	token = s.BeginMutationReceipt()
	s.AddNode(doomed)
	s.EvictFile("a.go")
	got = s.EndMutationReceipt(token)
	if !got.Complete || !slices.Equal(got.DefinitionFiles, []string{"a.go"}) {
		t.Fatalf("readd/remove frontier=%+v", got)
	}
}
func TestFileEvictionReceiptRefusesUnknownCandidatesAndScalarChanges(t *testing.T) {
	t.Run("unknown-candidate", func(t *testing.T) {
		s := newBase(t)
		s.AddNode(node("p", "Param", "a.go", "R", "go", graph.KindParam))
		token := s.BeginMutationReceipt()
		s.EvictFile("a.go")
		got := s.EndMutationReceipt(token)
		if got.Complete || got.IncompleteReason != "evicted_import_candidate_kind" {
			t.Fatalf("unknown candidate claimed exactness=%+v", got)
		}
	})
	t.Run("contract-scalar", func(t *testing.T) {
		s := newBase(t)
		owner := node("owner", "Owner", "b.go", "R", "go", graph.KindFunction)
		legacy := node("contract", "Contract", "a.go", "R", "go", graph.KindContract)
		e := edge(owner.ID, legacy.ID)
		e.CrossRepo = false
		e.Kind = graph.EdgeProvides
		e.FilePath = "b.go"
		s.AddBatch([]*graph.Node{owner, legacy}, []*graph.Edge{e})
		token := s.BeginMutationReceipt()
		s.EvictFile("a.go")
		got := s.EndMutationReceipt(token)
		if got.Complete || got.IncompleteReason != "evict_contract_scalar" {
			t.Fatalf("scalar mutation claimed exactness=%+v", got)
		}
		if s.GetNode(legacy.ID) == nil {
			t.Fatal("live owner did not retain contract")
		}
	})
}
func TestMutationReceiptKeepsRetainedNameAndResolvedImportTarget(t *testing.T) {
	s := newBase(t)
	n := node("a", "Same", "a.go", "R", "go", graph.KindFunction)
	n.QualName = "old.Same"
	s.AddNode(n)
	token := s.BeginMutationReceipt()
	next := *n
	next.QualName = "new.Same"
	s.AddNode(&next)
	got := s.EndMutationReceipt(token)
	if !got.Complete || !slices.Equal(got.EvictedNames, []string{"old.Same"}) {
		t.Fatalf("retained name reported evicted=%+v", got)
	}
	token = s.BeginMutationReceipt()
	e := edge(n.ID, "resolved-module")
	e.Kind = graph.EdgeImports
	e.Alias = "local"
	s.AddEdge(e)
	got = s.EndMutationReceipt(token)
	if !got.Complete || !slices.Equal(got.ImportCandidates, []string{"local", "resolved-module"}) {
		t.Fatalf("resolved import fallback=%+v", got)
	}
}
func TestMutationReceiptWindowStoresUniqueFacts(t *testing.T) {
	s := newBase(t)
	token := s.BeginMutationReceipt()
	for line := 0; line < 20; line++ {
		e := edge("a", "unresolved::Target")
		e.Line = line
		s.AddEdge(e)
	}
	window := s.receipts.active[token]
	if len(window.changedFiles) != 1 || len(window.unresolvedFiles) != 1 || len(window.targetIDs) != 1 || len(window.targetNames) != 1 {
		t.Fatal("window stored repeated facts")
	}
	got := s.EndMutationReceipt(token)
	if !got.Complete || !slices.Equal(got.ChangedFiles, []string{"src.go"}) || !slices.Equal(got.TargetIDs, []string{"unresolved::Target"}) {
		t.Fatalf("set materialization=%+v", got)
	}
}
