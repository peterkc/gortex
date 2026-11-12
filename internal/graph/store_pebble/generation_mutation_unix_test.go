//go:build darwin || linux

package store_pebble

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Exact existing generationPayloadStore and CheckoutGenerationStore method seams.
// Their larger consumer interfaces remain incomplete.
var _ interface {
	RemoveEdgesExact([]*graph.Edge) int
	AnnounceCheckoutRefresh() func()
	RequestWALReclaim()
} = (*store)(nil)

func TestExactEdgeRemovalKeepsSiblingSitesAndOtherGenerations(t *testing.T) {
	c := newCatalog(t)
	b, err := c.Begin(t.Context(), requestFor(c, "exact-remove", "v1"))
	checkContract(t, err)
	s := b.Store.(*store)
	s.AddBatch([]*graph.Node{node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction), node("R:b", "B", "R/b.go", "R", "go", graph.KindFunction)}, nil)
	first := &graph.Edge{From: "R:a", To: "R:b", Kind: graph.EdgeCalls, FilePath: "R/a.go", Line: 3}
	line, file, kind := *first, *first, *first
	line.Line, file.FilePath, kind.Kind = 4, "R/nested/字.go", graph.EdgeReferences
	checkContract(t, s.addCanonicalEdges([]edgeContribution{{first, "producer-a"}, {first, "producer-b"}}))
	s.AddBatch(nil, []*graph.Edge{&line, &file, &kind})
	c.primary.AddBatch(s.AllNodes(), []*graph.Edge{first, &line, &file, &kind})
	sibling := startBuild(t, c, requestFor(c, "exact-sibling", "v2"), "Sibling")
	r := baseRows{s.db}
	id, err := r.lookupEdge(first)
	checkContract(t, err)
	before := s.AnalysisMutationRevision()
	token := s.BeginMutationReceipt()
	borrowed := c.primary.AtGenerationStore(s.ViewGeneration()).(*store)
	if got := borrowed.RemoveEdgesExact([]*graph.Edge{nil, first, first, &file, {From: "missing", To: "R:b", Kind: graph.EdgeCalls}}); got != 2 {
		t.Fatal("removed count", got)
	}
	if got := s.EndMutationReceipt(token); got.Complete || got.IncompleteReason != "RemoveEdgesExact" {
		t.Fatal("exact deletion claimed a complete resolver frontier", got)
	}
	if s.AnalysisMutationRevision() <= before || c.primary.EdgeCount() != 4 || sibling.Store.EdgeCount() != 1 {
		t.Fatal("mutation missed its selected generation or changed another view")
	}
	if s.NodeCount() != 2 || s.EdgeCount() != 2 || len(s.GetInEdges("R:b")) != 2 || !reflect.DeepEqual(s.AllEdges(), []*graph.Edge{&line, &kind}) {
		t.Fatal("sibling edge identities or counters changed", s.AllEdges())
	}
	owners, err := r.owners(id)
	checkContract(t, err)
	if len(owners) != 0 {
		t.Fatal("deleted canonical ownership survived", owners)
	}
	publishBuild(t, c, b, changesFor(b.Version))
	checkContract(t, c.Close())
	opened, err := openCatalog(c.root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, opened.Close()) }()
	if got := opened.primary.AtGenerationStore(s.ViewGeneration()).AllEdges(); !reflect.DeepEqual(got, []*graph.Edge{&line, &kind}) {
		t.Fatal("sealed/restarted result lost exact identities", got)
	}
}

func TestExactEdgeRemovalNoChangeKeepsRevisionAndReceipt(t *testing.T) {
	s := newBase(t)
	e := &graph.Edge{From: "R:a", To: "external", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 2}
	s.AddEdge(e)
	before := s.AnalysisMutationRevision()
	token := s.BeginMutationReceipt()
	missing := *e
	missing.Line++
	for _, rows := range [][]*graph.Edge{nil, {nil}, {&missing, &missing}} {
		if s.RemoveEdgesExact(rows) != 0 || s.EdgeCount() != 1 || s.AnalysisMutationRevision() != before {
			t.Fatal("no-change deletion changed payload")
		}
	}
	if receipt := s.EndMutationReceipt(token); !receipt.Complete || receipt.IncompleteReason != "" {
		t.Fatal("no-change deletion invalidated receipt", receipt)
	}
	if s.RemoveEdgesExact([]*graph.Edge{e}) != 1 || s.RemoveEdgesExact([]*graph.Edge{e}) != 0 {
		t.Fatal("repeated deletion was not idempotent")
	}
}

func TestExactEdgeRemovalRefusesSealedWrites(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "exact-sealed", "v1"), "A")
	publishBuild(t, c, b, changesFor(b.Version))
	s := c.primary.AtGenerationStore(b.Store.(*store).ViewGeneration()).(*store)
	before, files := c.pointer, fileNames(t, c.root)
	if s.RemoveEdgesExact(nil) != 0 || s.RemoveEdgesExact([]*graph.Edge{nil}) != 0 {
		t.Fatal("empty sealed removal was not no-change")
	}
	var refused error
	func() {
		defer func() {
			if value := recover(); value != nil {
				refused, _ = value.(error)
			}
		}()
		s.RemoveEdgesExact([]*graph.Edge{s.AllEdges()[0]})
	}()
	if !errors.Is(refused, storage.ErrPayloadGenerationSealed) || s.EdgeCount() != 1 {
		t.Fatal("sealed exact deletion was not refused", refused)
	}
	nativeUnchanged(t, c, before, files)
	// The errorless graph mutation boundary retains the raised failure.
	if err := c.Close(); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal("sealed refusal was not retained", err)
	}
}

func TestExactEdgeRemovalFailureRollsBackWholeBatch(t *testing.T) {
	s, err := openBase(filepath.Join(t.TempDir(), "base"))
	checkContract(t, err)
	defer func() {
		if err := s.Close(); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Error(err)
		}
	}()
	first := &graph.Edge{From: "R:a", To: "terminal", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1}
	second := *first
	second.Line = 2
	s.AddBatch(nil, []*graph.Edge{first, &second})
	r := baseRows{s.db}
	firstID, err := r.lookupEdge(first)
	checkContract(t, err)
	badID, err := r.lookupEdge(&second)
	checkContract(t, err)
	checkContract(t, s.db.Set(numberKey('E', badID), []byte("bad edge"), pebble.Sync))
	token := s.BeginMutationReceipt()
	before := s.AnalysisMutationRevision()
	var refused error
	func() {
		defer func() {
			if value := recover(); value != nil {
				refused, _ = value.(error)
			}
		}()
		s.RemoveEdgesExact([]*graph.Edge{first, &second})
	}()
	if !errors.Is(refused, storage.ErrCatalogInvalidValue) || s.EdgeCount() != 2 || s.AnalysisMutationRevision() != before {
		t.Fatal("corrupt batch committed or hid its failure", refused)
	}
	got, err := r.edge(firstID)
	checkContract(t, err)
	if !reflect.DeepEqual(got, first) || !s.EndMutationReceipt(token).Complete {
		t.Fatal("rollback lost first edge or merged a failed receipt")
	}
}

func TestCheckoutRefreshSharesNativeWriteDemand(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "refresh", "v1"), "A")
	s := b.Store.(*store)
	other := newBase(t)
	first := c.primary.AnnounceCheckoutRefresh()
	second := s.AnnounceCheckoutRefresh()
	ordinary := s.AnnounceWrite()
	if !s.WriteWanted() || other.WriteWanted() {
		t.Fatal("refresh demand has wrong physical owner")
	}
	first()
	first()
	ordinary()
	ordinary()
	if !c.primary.WriteWanted() {
		t.Fatal("release dropped another refresh announcement")
	}
	second()
	second()
	if c.primary.WriteWanted() || s.WriteWanted() {
		t.Fatal("refresh release leaked write demand")
	}
}

func TestNativeWALReclaimHintChangesNothing(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "wal-hint", "v1"), "A")
	s := b.Store.(*store)
	before, files, mark := c.pointer, fileNames(t, c.root), s.WriteMark()
	for _, handle := range []*store{nil, c.primary, s, c.primary.AtGenerationStore(s.ViewGeneration()).(*store)} {
		handle.RequestWALReclaim()
	}
	nativeUnchanged(t, c, before, files)
	if s.WriteMark() != mark || s.Err() != nil || c.primary.WriteWanted() {
		t.Fatal("SQLite WAL hint changed native state")
	}
	checkContract(t, c.Close())
	s.RequestWALReclaim()
}
