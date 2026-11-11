//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestRecordedEdgesKeepEmptyPathAndDuplicateInputs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "catalog")
	c, err := openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, c.Close()) }()
	b, err := c.Begin(t.Context(), requestFor(c, "recorded-empty", "v1"))
	checkContract(t, err)
	s := b.Store.(*store)
	noFile := &graph.Edge{From: "R:a", To: "R:z", Kind: graph.EdgeCalls, Line: 1, Confidence: 0.75, Origin: "parser", Meta: map[string]any{"input": "empty"}}
	named := &graph.Edge{From: "R:a", To: "R:z", Kind: graph.EdgeCalls, FilePath: "R/a.go", Line: 2}
	s.AddBatch([]*graph.Node{node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction), node("R:z", "Z", "R/z.go", "R", "go", graph.KindFunction)}, []*graph.Edge{named, noFile})
	check := func(s *store) {
		t.Helper()
		if got := s.RecordedEdgesAt([]string{"", "R/a.go", "", "missing", "R/a.go"}); !reflect.DeepEqual(got, []*graph.Edge{noFile, named}) {
			t.Fatal("recording keys lost full rows", got)
		}
		if got := s.RecordedEdgesAt(nil); got != nil {
			t.Fatal(got)
		}
	}
	check(s)
	publishBuild(t, c, b, changesFor(b.Version))
	id := s.ViewGeneration()
	checkContract(t, c.Close())
	c, err = openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	check(c.primary.AtGenerationStore(id).(*store))
}

func TestRepoEdgeRowsHaveStableCrossRepositoryOrder(t *testing.T) {
	s := newBase(t)
	s.AddBatch([]*graph.Node{node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction), node("R:b", "B", "R/b.go", "R", "go", graph.KindFunction), node("S:a", "A", "S/a.go", "S", "go", graph.KindFunction)}, nil)
	ordered := []*graph.Edge{
		{From: "R:a", To: "dep::x", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1, Meta: map[string]any{"payload": "first"}},
		{From: "R:a", To: "dep::x", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 2},
		{From: "R:a", To: "dep::x", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 0},
		{From: "R:a", To: "dep::x", Kind: graph.EdgeReferences, FilePath: "a.go", Line: 1},
		{From: "R:a", To: "dep::y", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1},
		{From: "R:b", To: "dep::x", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1},
		{From: "S:a", To: "dep::x", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1},
	}
	for i := len(ordered) - 1; i >= 0; i-- {
		s.AddEdge(ordered[i])
	}
	var want []graph.RepoEdgeRow
	for i, e := range ordered {
		repo := "R"
		if i == len(ordered)-1 {
			repo = "S"
		}
		want = append(want, graph.RepoEdgeRow{RepoPrefix: repo, Edge: e})
	}
	for _, repos := range [][]string{{"S", "R", "S", "missing"}, {"R", "S"}} {
		if got := s.RepoEdgesByKinds(repos, []graph.EdgeKind{graph.EdgeReferences, graph.EdgeCalls, graph.EdgeCalls}); !reflect.DeepEqual(got, want) {
			t.Fatal("repo edge tuple order differs", got)
		}
	}
	if got := s.RepoEdgesByKinds([]string{"R"}, []graph.EdgeKind{""}); got != nil {
		t.Fatal(got)
	}
}

func TestRepoCensusOmitsStandaloneNodesAndEdges(t *testing.T) {
	s := newBase(t)
	s.AddBatch([]*graph.Node{node("u", "Unowned", "u.go", "", "go", graph.KindFunction), node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction)}, []*graph.Edge{{From: "u", To: "dep::outside", Kind: graph.EdgeCalls}})
	stats, err := s.RepoStatsContext(t.Context())
	checkContract(t, err)
	if len(stats) != 1 || stats["R"].TotalNodes != 1 {
		t.Fatal(stats)
	}
	memory, err := s.ScanRepoMemoryEstimates(t.Context())
	checkContract(t, err)
	if len(memory) != 1 || memory["R"].NodeCount != 1 {
		t.Fatal(memory)
	}
	if s.NodeCount() != 2 || s.EdgeCount() != 1 {
		t.Fatal("repository census changed global rows")
	}
}

func TestLanguageCensusUsesCountersAndContentMemberships(t *testing.T) {
	c := newCatalog(t)
	b, err := c.Begin(t.Context(), requestFor(c, "language-counters", "v1"))
	checkContract(t, err)
	s := b.Store.(*store)
	code := node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction)
	doc := node("R:doc", "Doc", "R/doc.md", "R", "go", graph.KindDoc)
	doc.Meta["data_class"] = "content"
	contentFunction := node("R:content-fn", "Fn", "R/content.go", "R", "go", graph.KindFunction)
	contentFunction.Meta["data_class"] = "content"
	authoredDoc := node("R:authored", "Authored", "R/authored.md", "R", "markdown", graph.KindDoc)
	blank := node("R:blank", "Blank", "R/blank", "R", "", graph.KindFile)
	standalone := node("u", "Standalone", "u.go", "", "go", graph.KindFunction)
	s.AddBatch([]*graph.Node{code, doc, contentFunction, authoredDoc, blank, standalone}, nil)
	check := func(s *store, want map[string]map[string]int) {
		t.Helper()
		got, err := s.RepoLanguageCountsContext(t.Context(), []string{"R", "", "R", "missing"})
		checkContract(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatal(got, want)
		}
	}
	check(s, map[string]map[string]int{"R": {"go": 2, "markdown": 1}, "": {"go": 1}})
	doc.Meta["data_class"] = "derived"
	s.AddNode(doc)
	s.EvictFile("R/content.go")
	want := map[string]map[string]int{"R": {"go": 2, "markdown": 1}, "": {"go": 1}}
	check(s, want)
	publishBuild(t, c, b, changesFor(b.Version))
	check(c.primary.AtGenerationStore(s.ViewGeneration()).(*store), want)
	corruptNativeMeta(t, s, "R:a")
	check(s, want)
	// A corrupt non-content header is not part of this maintained-counter census.
	r := baseRows{s.db}
	id, err := r.nodeLocal(code.ID)
	checkContract(t, err)
	checkContract(t, s.db.Set(numberKey('N', id), []byte("corrupt header"), pebble.Sync))
	check(s, want)
}

func TestLanguageCensusRefusesInconsistentContentCounts(t *testing.T) {
	s := newBase(t)
	doc := node("R:doc", "Doc", "R/doc.md", "R", "go", graph.KindDoc)
	doc.Meta["data_class"] = "content"
	s.AddNode(doc)
	r := baseRows{s.db}
	repo, err := r.dictID("R")
	checkContract(t, err)
	kind, err := r.dictID(string(graph.KindDoc))
	checkContract(t, err)
	lang, err := r.dictID("go")
	checkContract(t, err)
	checkContract(t, s.db.Delete(numberKey('C', repo, kind, lang), pebble.Sync))
	got, err := s.RepoLanguageCountsContext(t.Context(), []string{"R"})
	if !errors.Is(err, storage.ErrCatalogInvalidValue) || got != nil {
		t.Fatal("inconsistent content counts accepted", got, err)
	}
}

func TestRecordedIndexRejectsMisfiledReferenceWithEqualCount(t *testing.T) {
	s := newBase(t)
	e := &graph.Edge{From: "R:a", To: "R:z", Kind: graph.EdgeCalls, FilePath: "R/a.go"}
	s.AddBatch([]*graph.Node{node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction), node("R:z", "Z", "R/z.go", "R", "go", graph.KindFunction)}, []*graph.Edge{e})
	r := baseRows{s.db}
	eid, err := r.lookupEdge(e)
	checkContract(t, err)
	file, err := r.dictID(e.FilePath)
	checkContract(t, err)
	wrong, err := r.dictID("R/z.go")
	checkContract(t, err)
	batch := s.db.NewBatch()
	checkContract(t, batch.Delete(numberKey('f', file, eid), nil))
	checkContract(t, batch.Set(numberKey('f', wrong, eid), localBytes(eid), nil))
	checkContract(t, batch.Commit(pebble.Sync))
	checkContract(t, batch.Close())
	if _, _, err := validateBaseRows(t.Context(), r); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal("misfiled forward reference accepted", err)
	}
}

func TestBulkLoadAllowsSidecarsAndUsesOnlyGraphCounts(t *testing.T) {
	c := newCatalog(t)
	b, err := c.Begin(t.Context(), requestFor(c, "bulk-sidecars", "v1"))
	checkContract(t, err)
	s := b.Store.(*store)
	id := s.ViewGeneration()
	checkContract(t, s.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "a.go"}}))
	opened, err := s.BeginGenerationBulkLoad(id)
	checkContract(t, err)
	if !opened {
		t.Fatal("sidecar-only generation refused")
	}
	checkContract(t, s.EndGenerationBulkLoad())
	s.AddNode(node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction))
	if _, err := s.BeginGenerationBulkLoad(id); !errors.Is(err, storage.ErrGenerationBulkLoadPopulated) {
		t.Fatal(err)
	}
	s.EvictRepo("R")
	opened, err = s.BeginGenerationBulkLoad(id)
	checkContract(t, err)
	if !opened {
		t.Fatal("empty graph with retained dictionary refused")
	}
	checkContract(t, s.EndGenerationBulkLoad())
}

func TestBulkLoadRefusesClosedAdmissionAndRetainedFailure(t *testing.T) {
	for _, kind := range []string{"closed", "admission", "retained"} {
		t.Run(kind, func(t *testing.T) {
			c, err := openCatalog(filepath.Join(t.TempDir(), "catalog"), catalogOptions{})
			checkContract(t, err)
			defer func() {
				err := c.Close()
				if kind == "retained" {
					if err == nil {
						t.Error("lost retained failure")
					}
				} else {
					checkContract(t, err)
				}
			}()
			b, err := c.Begin(t.Context(), requestFor(c, "bulk-refusal", "v1"))
			checkContract(t, err)
			s := b.Store.(*store)
			id := s.ViewGeneration()
			want := errors.New("retained storage failure")
			switch kind {
			case "closed":
				checkContract(t, s.Close())
			case "admission":
				b.attempt.claim.Store(nil)
			case "retained":
				if err := s.retain(want); !errors.Is(err, want) {
					t.Fatal(err)
				}
			}
			opened, err := c.primary.BeginGenerationBulkLoad(id)
			if err == nil || opened || c.identity.bulk != nil {
				t.Fatal("invalid bulk admission accepted", opened, err)
			}
			if kind == "closed" && !errors.Is(err, pebble.ErrClosed) {
				t.Fatal(err)
			}
			if kind == "retained" && !errors.Is(err, want) {
				t.Fatal(err)
			}
		})
	}
}

func TestBulkLoadCounterCapAndEndOwnership(t *testing.T) {
	c := newCatalog(t)
	c.generationHighWater = 256
	b, err := c.Begin(t.Context(), requestFor(c, "bulk-cap", "v1"))
	checkContract(t, err)
	s := b.Store.(*store)
	id := s.ViewGeneration()
	c.identity.counters = map[int64]storage.GenerationWriteCounters{}
	for n := int64(1); n <= 256; n++ {
		c.identity.counters[n] = storage.GenerationWriteCounters{GenerationID: n, WindowOpened: true}
	}
	opened, err := s.BeginGenerationBulkLoad(id)
	checkContract(t, err)
	if !opened || len(c.identity.counters) != 256 {
		t.Fatal("counter retention not bounded")
	}
	if _, ok := c.identity.counters[1]; ok {
		t.Fatal("oldest counter retained")
	}
	if _, ok := c.identity.counters[id]; !ok {
		t.Fatal("new counter discarded")
	}
	other, err := c.Begin(t.Context(), requestFor(c, "bulk-other-end", "v2"))
	checkContract(t, err)
	checkContract(t, other.Store.(*store).EndGenerationBulkLoad())
	if c.identity.bulk != s.baseCore {
		t.Fatal("other generation ended window")
	}
	checkContract(t, c.primary.AtGenerationStore(id).(*store).EndGenerationBulkLoad())
	if c.identity.bulk != nil {
		t.Fatal("same generation handle could not end window")
	}
	opened, err = s.BeginGenerationBulkLoad(id)
	checkContract(t, err)
	if !opened {
		t.Fatal("second window unavailable")
	}
	checkContract(t, c.primary.EndGenerationBulkLoad())
	if c.identity.bulk != nil {
		t.Fatal("primary could not end window")
	}
}

func TestNativeWriteFailureNoticesExcludeContextStops(t *testing.T) {
	s := newBase(t)
	s.identity.writeMu.Lock()
	for _, err := range []error{nil, context.Canceled, context.DeadlineExceeded, errors.Join(errors.New("wrapped"), context.Canceled)} {
		s.noteNativeWriteFailure(err)
	}
	s.identity.writeMu.Unlock()
	if got := s.StorageFailures(); got != nil {
		t.Fatal("context stop reported as storage failure", got)
	}
	s.identity.writeMu.Lock()
	s.noteNativeWriteFailure(errors.New("native write failed"))
	s.identity.writeMu.Unlock()
	if got := s.StorageFailures(); len(got) != 1 || got[0].GenerationID != 0 {
		t.Fatal(got)
	}
}
