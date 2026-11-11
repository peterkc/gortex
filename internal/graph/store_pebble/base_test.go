package store_pebble

import (
	"encoding/binary"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/storetest"
	"github.com/zzet/gortex/internal/storage"
)

func newBase(t *testing.T) *store {
	t.Helper()
	s, err := openBase(filepath.Join(t.TempDir(), "base"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}
func node(id, name, file, repo, language string, kind graph.NodeKind) *graph.Node {
	return &graph.Node{ID: id, Name: name, QualName: "pkg." + name, FilePath: file, RepoPrefix: repo, Language: language, Kind: kind, StartLine: 2, EndLine: 8, StartColumn: 3, EndColumn: 17, WorkspaceID: "workspace", ProjectID: "project", AbsoluteFilePath: "/project/" + file, Meta: map[string]any{"signature": "func " + name + "()", "nested": map[string]any{"value": float64(3)}, "is_exported": true}}
}
func edge(from, to string) *graph.Edge {
	return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: "src.go", Line: 5, Confidence: 0.875, ConfidenceLabel: "ast_resolved", Origin: graph.OriginASTResolved, Tier: "ast", CrossRepo: true, Context: "call", ReturnUsage: "assigned", Via: "native", Alias: "alias", NameOnly: true, Provisional: true, Meta: map[string]any{"semantic_source": "fixture", "number": float64(7)}}
}
func ids(nodes []*graph.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.ID)
	}
	slices.Sort(out)
	return out
}
func wantIDs(t *testing.T, got []*graph.Node, want ...string) {
	t.Helper()
	slices.Sort(want)
	if !slices.Equal(ids(got), want) {
		t.Fatalf("IDs=%v, want %v", ids(got), want)
	}
}

func TestBaseCanonicalLayout(t *testing.T) {
	s, openErr := openBase(filepath.Join(t.TempDir(), "base"))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer s.Close()
	a := node("z", "Same", "a.go", "R", "go", graph.KindFunction)
	b := node("a", "Same", "b.go", "S", "rust", graph.KindType)
	s.AddBatch([]*graph.Node{a, b}, nil)
	e := edge(a.ID, b.ID)
	if err := s.addCanonicalEdges([]edgeContribution{{e, "extractor"}, {e, "resolver"}, {e, "extractor"}}); err != nil {
		t.Fatal(err)
	}
	counts := make(map[byte]int)
	s.read(func(r baseRows) error {
		return r.scan(nil, func(k, v []byte) (bool, error) {
			counts[k[0]]++
			switch k[0] {
			case 'N', 'E':
				if len(k) != 9 {
					t.Errorf("payload key width %d", len(k))
				}
			case 'L':
				if _, err := parseLocal(v); err != nil {
					t.Error(err)
				}
			case 'A', 'Q', 'P', 'R', 'B', 'G', 'K', 'H', 'h', 'J', 'X', 'O', 'I', 'k', 'F', 'Y', 'r', 'W':
				if (len(k)-1)%8 != 0 || len(v) != 8 {
					t.Errorf("non-integer secondary %q: %x -> %x", k[0], k, v)
				}
			}
			return true, nil
		})
	})
	if counts['N'] != 2 || counts['L'] != 2 || counts['E'] != 1 || counts['O'] != 1 || counts['I'] != 1 || counts['W'] != 2 {
		t.Fatalf("layout counts=%v", counts)
	}
	s.read(func(r baseRows) error {
		for _, local := range []uint64{1, 2} {
			n, err := r.node(local)
			if err != nil || n == nil {
				t.Fatalf("dense node %d: %v %v", local, n, err)
			}
		}
		eids, err := r.local([]byte{'M', 'e'})
		if err != nil {
			return err
		}
		owners, err := r.owners(eids)
		if err != nil {
			return err
		}
		names := []string{}
		for _, owner := range owners {
			name, err := r.text(owner)
			if err != nil {
				return err
			}
			names = append(names, name)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"extractor", "resolver"}) {
			t.Errorf("owners=%v", names)
		}
		return nil
	})
	// Equal key and different payload must refuse the complete contribution batch.
	conflict := *e
	conflict.Origin = graph.OriginLSPResolved
	fresh := edge(a.ID, "external::new")
	err := s.addCanonicalEdges([]edgeContribution{{fresh, "new-owner"}, {&conflict, "conflict-owner"}})
	var typed *canonicalConflict
	if !errors.As(err, &typed) {
		t.Fatalf("conflict=%v", err)
	}
	if s.EdgeCount() != 1 || len(s.GetInEdges("external::new")) != 0 {
		t.Fatal("rejected contribution batch changed graph")
	}
	// The rejected write is retained so a later seal cannot certify this build.
	if s.Err() == nil {
		t.Fatal("canonical failure was not retained")
	}
	if err := s.Close(); err == nil {
		t.Fatal("Close lost retained failure")
	}
}

func TestBaseStoreReaderRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "base")
	s, err := openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	a := node("z", "Same", "a.go", "R", "go", graph.KindFunction)
	b := node("a", "Same", "b.go", "S", "rust", graph.KindType)
	a.FetchedAt = time.Date(2026, 1, 2, 3, 4, 5, 123, time.UTC)
	a.Meta["integer"] = int(7)
	a.Meta["timestamp"] = int64(123)
	a.Meta["unsigned"] = uint64(456)
	a.Meta["names"] = []string{"A", "B"}
	a.Meta["values"] = []float64{0.25, 0.5}
	a.Meta["maps"] = []map[string]any{{"count": int(4)}}
	a.Meta["mixed"] = []any{"text", int64(9), true, nil}
	a.Meta["shape"] = &contracts.Shape{}
	e := edge(a.ID, b.ID)
	s.AddBatch([]*graph.Node{a, b}, []*graph.Edge{e})
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	var reader graph.Reader = s
	if !reflect.DeepEqual(reader.GetNode(a.ID), a) || !reflect.DeepEqual(reader.GetNode(b.ID), b) {
		t.Fatal("point lookup lost node fields")
	}
	for _, got := range [][]*graph.Edge{reader.GetOutEdges(a.ID), reader.GetInEdges(b.ID), reader.GetOutEdgesByNodeIDs([]string{a.ID, a.ID, "missing"})[a.ID], reader.GetInEdgesByNodeIDs([]string{b.ID})[b.ID]} {
		if len(got) != 1 || !reflect.DeepEqual(got[0], e) {
			t.Fatalf("edge round trip=%+v", got)
		}
	}
	wantIDs(t, reader.FindNodesByName("Same"), "a", "z")
	wantIDs(t, s.GetFileNodes("a.go"), "z")
	wantIDs(t, s.FindNodesByNameInRepo("Same", "S"), "a")
	if got := s.GetNodesByQualNames([]string{"pkg.Same", "pkg.Same", "missing", ""}); len(got) != 1 || !slices.Equal(ids(got["pkg.Same"]), []string{"a", "z"}) {
		t.Fatalf("qualified batch=%v", got)
	}
	if s.GetNodeByQualName("pkg.Same").ID != "a" {
		t.Fatal("qualified tie did not use logical ID")
	}
	if got := s.GetFileNodesByPaths([]string{"a.go", "a.go", "missing", ""}); len(got) != 1 || !reflect.DeepEqual(got["a.go"][0], a) {
		t.Fatalf("file batch=%v", got)
	}
	if got := s.FindNodesByNames([]string{"Same", "Same", "missing", ""}); len(got) != 1 || len(got["Same"]) != 2 {
		t.Fatalf("name batch=%v", got)
	}
	if got := reader.GetNodesByIDs([]string{"z", "z", "missing", ""}); len(got) != 1 || !reflect.DeepEqual(got["z"], a) {
		t.Fatalf("ID batch=%v", got)
	}
	detached := s.GetNode(a.ID)
	detached.Meta["signature"] = "changed"
	if reflect.DeepEqual(detached, s.GetNode(a.ID)) {
		t.Fatal("reads alias durable rows")
	}
	candidates := s.GetEdgeCandidates([]graph.EdgeEndpoint{{From: a.ID, To: b.ID}, {From: a.ID, To: b.ID}}, []graph.EdgeSite{{From: a.ID, Line: e.Line}, {From: a.ID, Line: e.Line, Kind: e.Kind}})
	if !reflect.DeepEqual(candidates.Endpoint(a.ID, b.ID), e) || len(candidates.Site(a.ID, e.Line, e.Kind)) != 1 || len(candidates.Site(a.ID, e.Line, "")) != 1 {
		t.Fatal("candidate shapes or duplicate handling differ")
	}
	if candidates.Endpoint(a.ID, b.ID) != candidates.Site(a.ID, e.Line, e.Kind)[0] {
		t.Fatal("candidate shapes lost shared pointer")
	}
	if s.GetNode("missing") != nil || s.GetNodeByQualName("missing") != nil || len(s.GetOutEdges("missing")) != 0 || len(s.GetInEdgesByNodeIDs([]string{"missing"})) != 0 || len(s.GetNodesByIDs(nil)) != 0 || len(s.GetFileNodesByPaths(nil)) != 0 || len(s.GetNodesByQualNames(nil)) != 0 {
		t.Fatal("missing/empty lookup returned data")
	}
}

func TestBaseNativePredicatesAndEarlyStop(t *testing.T) {
	s := newBase(t)
	a := node("z", "Target", "a.go", "R", "go", graph.KindFunction)
	b := node("a", "Other", "b.go", "S", "rust", graph.KindType)
	content := node("c", "Content", "c.md", "R", "markdown", graph.KindDoc)
	content.Meta["data_class"] = "content"
	s.AddBatch([]*graph.Node{a, b, content}, []*graph.Edge{edge("z", "unresolved::target"), edge("z", "R::unresolved::fnvalue::hidden")})
	wantIDs(t, s.GetRepoNodesByLanguage("R", "go"), "z")
	wantIDs(t, s.GetNodesByLanguage("rust"), "a")
	wantIDs(t, s.GetRepoNodes("R"), "c", "z")
	wantIDs(t, s.GetRepoNodes(""))
	wantIDs(t, s.GetRepoNodesByLanguage("", "go"))
	wantIDs(t, s.GetNodesByLanguage("missing"))
	wantIDs(t, s.GetRepoNonContentNodes("missing"))
	// Corrupt non-matching payloads: native predicates must not hydrate them.
	r := baseRows{s.db}
	raw, err := r.get(numberKey('N', 3))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.db.Set(numberKey('N', 3), []byte("corrupt"), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	wantIDs(t, s.GetRepoNodesByLanguage("R", "go"), "z")
	wantIDs(t, s.GetNodesByLanguage("rust"), "a")
	wantIDs(t, s.GetRepoNonContentNodes("R"), "z")
	wantIDs(t, s.GetRepoNonContentNodes(""), "a", "z")
	wantIDs(t, s.FindNodesByNameContaining("tArGeT", 1), "z")
	wantIDs(t, s.FindNodesByNameContaining("", 1))
	wantIDs(t, s.FindNodesByNameContaining("%", 1))
	if err = s.db.Set(numberKey('N', 3), raw, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	// A second matching payload is unreadable. A broken early-stop reaches it.
	second := node("second", "Target", "second.go", "R", "go", graph.KindFunction)
	s.AddNode(second)
	if err = s.db.Set(numberKey('N', 4), []byte("corrupt"), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	count := 0
	for n := range s.NodesByKind(graph.KindFunction) {
		if n.ID != "z" {
			t.Fatal(n.ID)
		}
		count++
		break
	}
	if count != 1 {
		t.Fatal("node iterator missed first row")
	}
	wantIDs(t, s.FindNodesByNameContaining("target", 1), "z")
	if err = s.db.Set(numberKey('E', 2), []byte("corrupt"), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	count = 0
	for range s.EdgesByKind(graph.EdgeCalls) {
		count++
		break
	}
	if count != 1 {
		t.Fatal("edge iterator missed first row")
	}
	count = 0
	for e := range s.EdgesWithUnresolvedTarget() {
		if e.To != "unresolved::target" {
			t.Fatal(e.To)
		}
		count++
	}
	if count != 1 {
		t.Fatal("placeholder was not excluded")
	}
	// Unmatched kinds are empty and do not touch unrelated corrupt rows.
	for range s.EdgesByKind(graph.EdgeReads) {
		t.Fatal("unexpected edge")
	}
	for range s.NodesByKind(graph.KindMethod) {
		t.Fatal("unexpected node")
	}
}

func TestBaseIteratorCallbacksMayReadAndWrite(t *testing.T) {
	s, err := openBase(filepath.Join(t.TempDir(), "base"))
	if err != nil {
		t.Fatal(err)
	}
	s.AddNode(node("original", "Original", "a.go", "R", "go", graph.KindFunction))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for n := range s.NodesByKind(graph.KindFunction) {
			s.GetNode(n.ID)
			s.AddNode(node("added", "Added", "b.go", "R", "go", graph.KindFunction))
		}
	}()
	select {
	case <-done:
		defer s.Close()
		if s.NodeCount() != 2 {
			t.Fatal("callback write did not complete")
		}
	case <-time.After(5 * time.Second):
		// Do not call Close on the failed path: it would wait for the deadlocked
		// reader and turn a bounded regression failure into a package timeout.
		t.Fatal("iterator callback blocked a nested Store read or write")
	}
}

func TestBaseReindexMatchesStoreContract(t *testing.T) {
	factory := func(t *testing.T) graph.Store { return newBase(t) }
	t.Run("ConvergencePayload", func(t *testing.T) {
		for _, refresh := range []bool{false, true} {
			s := newBase(t)
			stationary := edge("caller", "target")
			stationary.Origin = "stationary"
			moving := *stationary
			moving.To = "old"
			moving.Origin = "mover"
			s.AddBatch(nil, []*graph.Edge{&moving, stationary})
			next := moving
			next.To = "target"
			batch := []graph.EdgeReindex{{Edge: &next, OldTo: "old"}}
			want := *stationary
			if refresh {
				updated := *stationary
				updated.Origin = "refreshed"
				batch = append(batch, graph.EdgeReindex{Edge: &updated, OldTo: "target"})
				want = updated
			}
			s.ReindexEdges(batch)
			for _, rows := range [][]*graph.Edge{s.AllEdges(), s.GetOutEdges("caller"), s.GetInEdges("target")} {
				if len(rows) != 1 || !reflect.DeepEqual(*rows[0], want) {
					t.Fatalf("stationary winner=%v, want %+v", rows, want)
				}
			}
			if len(s.GetInEdges("old")) != 0 {
				t.Fatal("losing mover left old adjacency")
			}
		}
	})
	t.Run("MovingSiblings", func(t *testing.T) { storetest.RunReindexMovingSiblings(t, factory) })
	t.Run("LegacyAndStationary", func(t *testing.T) {
		s := newBase(t)
		e := edge("from", "old")
		s.AddEdge(e)
		refresh := *e
		refresh.Origin = "ignored"
		s.ReindexEdge(&refresh, "old")
		if s.GetOutEdges("from")[0].Origin != e.Origin {
			t.Fatal("legacy no-change call refreshed payload")
		}
		refresh.To = "new"
		s.ReindexEdge(&refresh, "old")
		if len(s.GetInEdges("old")) != 0 || len(s.GetInEdges("new")) != 1 {
			t.Fatal("legacy move left stale adjacency")
		}
		refresh.Origin = "first"
		last := refresh
		last.Origin = "last"
		s.ReindexEdges([]graph.EdgeReindex{{Edge: &refresh, OldTo: "new"}, {Edge: &last, OldTo: "new"}, {}})
		if got := s.GetOutEdges("from"); len(got) != 1 || got[0].Origin != "last" {
			t.Fatalf("ordered stationary refresh=%v", got)
		}
		s.ReindexEdges(nil)
		s.ReindexEdge(nil, "")
	})
}

func TestBaseMutationsAndCounters(t *testing.T) {
	s := newBase(t)
	// An explicit terminal is not a fabricated tracked node; a later real node
	// replaces its local reference in both directions without losing the edge.
	e := edge("late", "external::pkg::fn")
	s.AddEdge(e)
	if s.NodeCount() != 0 || s.GetNode("late") != nil {
		t.Fatal("terminal counted as a node")
	}
	a := node("late", "Old", "src.go", "R", "go", graph.KindFunction)
	s.AddNode(a)
	if !reflect.DeepEqual(s.GetOutEdges("late")[0], e) || len(s.GetRepoEdges("R")) != 1 {
		t.Fatal("terminal promotion lost adjacency")
	}
	b := node("b", "B", "b.go", "", "go", graph.KindType)
	s.AddNode(b)
	changed := *a
	changed.Name = "New"
	changed.QualName = "other.New"
	changed.FilePath = "new.go"
	changed.Language = "rust"
	changed.RepoPrefix = "S"
	s.AddNode(&changed)
	wantIDs(t, s.FindNodesByName("Old"))
	wantIDs(t, s.GetFileNodes("src.go"))
	wantIDs(t, s.GetRepoNodes("R"))
	wantIDs(t, s.GetRepoNodesByLanguage("S", "rust"), "late")
	if len(s.GetRepoEdges("R")) != 0 || len(s.GetRepoEdges("S")) != 1 || len(s.GetRepoEdges("")) != 0 {
		t.Fatal("repo edge index did not follow node upsert")
	}
	got := s.Stats()
	if got.TotalNodes != 2 || got.TotalEdges != 1 || got.ByKind["function"] != 1 || got.ByLanguage["rust"] != 1 || got.ByLanguage["go"] != 1 {
		t.Fatalf("stats=%+v", got)
	}
	repo := s.RepoStats()
	if len(repo) != 1 || repo["S"].TotalNodes != 1 || repo["S"].TotalEdges != 1 || !slices.Equal(s.RepoPrefixes(), []string{"S"}) {
		t.Fatalf("repo stats=%v", repo)
	}
	if s.RepoMemoryEstimate("S").NodeCount != 1 || s.RepoMemoryEstimate("S").EdgeCount != 1 || s.AllRepoMemoryEstimates()["S"].EdgeCount != 1 || s.RepoMemoryEstimate("missing").NodeCount != 0 {
		t.Fatal("maintained counters differ")
	}
	resolveMutex := s.ResolveMutex()
	if resolveMutex == nil || resolveMutex != s.ResolveMutex() || s.ProxyNodeCountAtLeast(1) || s.ProxyNodeCountAtLeast(0) {
		t.Fatal("coordination or durable proxy contract differs")
	}
	if !slices.Equal(s.DistinctExternalTargets([]graph.EdgeKind{graph.EdgeCalls, graph.EdgeCalls, ""}, ".go"), []string{"external::pkg::fn"}) || len(s.DistinctExternalTargets(nil, "")) != 0 || len(s.DistinctExternalTargets([]graph.EdgeKind{graph.EdgeReads}, "")) != 0 || len(s.DistinctExternalTargets([]graph.EdgeKind{graph.EdgeCalls}, ".rs")) != 0 {
		t.Fatal("external predicate differs")
	}
	duplicate := *e
	duplicate.Origin = "ignored"
	s.AddEdge(&duplicate)
	if s.GetOutEdges("late")[0].Origin != e.Origin {
		t.Fatal("AddEdge overwrote stationary payload")
	}
	if !s.SetEdgeProvenance(e, graph.OriginLSPResolved) || s.SetEdgeProvenance(e, graph.OriginLSPResolved) || s.SetEdgeProvenance(nil, "x") || s.SetEdgeProvenance(edge("missing", "x"), "x") {
		t.Fatal("provenance change/no-change differs")
	}
	if e.Origin != graph.OriginLSPResolved || e.Tier != "lsp" || s.EdgeIdentityRevisions() != 1 {
		t.Fatal("provenance fields or revision lost")
	}
	if got := s.SetEdgeProvenanceBatch([]graph.EdgeProvenanceUpdate{{Edge: e, NewOrigin: "one"}, {Edge: e, NewOrigin: "two"}, {Edge: e, NewOrigin: "two"}, {}}); got != 2 {
		t.Fatalf("ordered promotions=%d", got)
	}
	detachedProvenance := *e
	detachedProvenance.Tier = ""
	if !s.SetEdgeProvenance(&detachedProvenance, "clear-tier") || s.GetOutEdges("late")[0].Tier != "" {
		t.Fatal("detached caller's empty tier was not persisted")
	}
	if s.SetEdgeProvenanceBatch(nil) != 0 || s.VerifyEdgeIdentities() != nil {
		t.Fatal("empty mutation or verification failed")
	}
	if n, e := s.EvictFile("src.go"); n != 0 || e != 0 {
		t.Fatalf("recording-file eviction=%d,%d", n, e)
	}
	s.AddEdge(edge("late", "b"))
	if !s.RemoveEdge("late", "b", graph.EdgeCalls) || s.RemoveEdge("late", "b", graph.EdgeCalls) || s.RemoveEdge("missing", "b", graph.EdgeCalls) {
		t.Fatal("remove semantics differ")
	}
	s.AddEdge(edge("late", "b"))
	if n, e := s.EvictRepo(""); n != 1 || e != 1 {
		t.Fatalf("empty-prefix eviction=%d,%d", n, e)
	}
	if n, e := s.EvictFile("new.go"); n != 1 || e != 1 {
		t.Fatalf("file eviction=%d,%d", n, e)
	}
	if n, e := s.EvictRepo("missing"); n != 0 || e != 0 {
		t.Fatal("missing eviction changed state")
	}
	s.AddNode(nil)
	s.AddNode(&graph.Node{})
	s.AddEdge(nil)
	s.AddBatch(nil, nil)
	proxy := node("remote:peer~x", "Proxy", "x.go", "R", "go", graph.KindFunction)
	proxy.Stub = true
	proxy.Origin = "remote:peer"
	s.AddNode(proxy)
	s.AddEdge(edge(proxy.ID, "late"))
	s.AddEdge(&graph.Edge{From: "late", To: "type#param:bad", Kind: graph.EdgeImplements})
	if s.NodeCount() != 0 || s.EdgeCount() != 0 || len(s.AllNodes()) != 0 || len(s.AllEdges()) != 0 || len(s.RepoPrefixes()) != 0 || len(s.AllRepoMemoryEstimates()) != 0 {
		t.Fatal("eviction left rows or counters")
	}
}

func TestBaseRefusals(t *testing.T) {
	t.Run("JoinedErrors", func(t *testing.T) {
		s, err := openBase(filepath.Join(t.TempDir(), "base"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		operation, cleanup := errors.New("operation"), errors.New("cleanup")
		err = s.retain(errors.Join(&storage.StorageError{Err: operation}, cleanup))
		if !errors.Is(err, operation) || !errors.Is(err, cleanup) || !errors.Is(s.Err(), cleanup) {
			t.Fatal("retained storage error dropped a joined cleanup failure")
		}
	})
	t.Run("NativeOwnerLock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "base")
		s, err := openBase(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		another, err := openBase(path)
		if err == nil {
			another.Close()
			t.Fatal("second writable owner opened")
		}
	})
	t.Run("Version", func(t *testing.T) {
		for _, version := range [][]byte{localBytes(2), {1}} {
			path := filepath.Join(t.TempDir(), "base")
			db, err := pebble.Open(path, &pebble.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if err = db.Set([]byte{'V'}, version, pebble.Sync); err != nil {
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := openBase(path)
			if s != nil || !errors.Is(err, storage.ErrCatalogInvalidValue) {
				t.Fatalf("bad version opened: %v", err)
			}
		}
	})
	t.Run("UnversionedData", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "base")
		db, err := pebble.Open(path, &pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err = db.Set([]byte("foreign"), []byte("data"), pebble.Sync); err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := openBase(path)
		if s != nil || !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatalf("foreign base opened: %v", err)
		}
	})
	for _, name := range []string{"InvalidMetadata", "NonFiniteConfidence", "MissingOwner", "InvalidCanonicalEdge"} {
		t.Run(name, func(t *testing.T) {
			s, err := openBase(filepath.Join(t.TempDir(), "base"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			switch name {
			case "InvalidMetadata":
				n := node("x", "X", "x.go", "R", "go", graph.KindFunction)
				n.Meta["bad"] = make(chan int)
				err = s.AddBatchChecked([]*graph.Node{n}, nil)
			case "NonFiniteConfidence":
				e := edge("a", "b")
				e.Confidence = math.Inf(1)
				err = s.AddBatchChecked(nil, []*graph.Edge{e})
			case "MissingOwner":
				err = s.addCanonicalEdges([]edgeContribution{{Edge: edge("a", "b")}})
			case "InvalidCanonicalEdge":
				err = s.addCanonicalEdges([]edgeContribution{{Edge: &graph.Edge{From: "a", To: "type#param:bad", Kind: graph.EdgeImplements}, Owner: "owner"}})
			}
			var typed *storage.StorageError
			if !errors.As(err, &typed) || s.Err() == nil || s.NodeCount() != 0 || s.EdgeCount() != 0 {
				t.Fatalf("refusal lost error or committed rows: %v", err)
			}
			if err = s.AddBatchChecked([]*graph.Node{node("valid", "V", "x.go", "R", "go", graph.KindFunction)}, nil); err == nil {
				t.Fatal("failed private build accepted more writes")
			}
		})
	}
	t.Run("CorruptPayload", func(t *testing.T) {
		s, err := openBase(filepath.Join(t.TempDir(), "base"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.AddNode(node("a", "A", "a.go", "R", "go", graph.KindFunction))
		if err = s.db.Set(numberKey('N', 1), []byte("bad"), pebble.Sync); err != nil {
			t.Fatal(err)
		}
		defer func() {
			p := recover()
			typed, ok := p.(*storage.StorageError)
			if !ok || typed == nil || s.Err() == nil {
				t.Fatalf("corrupt read did not retain typed panic: %v", p)
			}
		}()
		s.GetNode("a")
	})
	t.Run("Closed", func(t *testing.T) {
		s, err := openBase(filepath.Join(t.TempDir(), "base"))
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		if err = s.AddBatchChecked(nil, nil); !errors.Is(err, pebble.ErrClosed) {
			t.Fatalf("closed write=%v", err)
		}
		defer func() {
			if _, ok := recover().(*storage.StorageError); !ok {
				t.Fatal("closed read did not report storage failure")
			}
		}()
		s.NodeCount()
	})
	t.Run("CodecBounds", func(t *testing.T) {
		good := encodeFields([]uint64{1}, "value")
		badOffset := slices.Clone(good)
		binary.LittleEndian.PutUint64(badOffset[8:], 0)
		badLength := slices.Clone(good)
		binary.LittleEndian.PutUint64(badLength[16:], math.MaxUint64)
		for _, raw := range [][]byte{good[:7], badOffset, badLength, append(slices.Clone(good), 0)} {
			if _, _, err := decodeFields(raw, 1, 1); !errors.Is(err, storage.ErrCatalogInvalidValue) {
				t.Fatalf("invalid offsets accepted: %x", raw)
			}
		}
		if _, err := parseLocal([]byte{1}); err == nil {
			t.Fatal("short local accepted")
		}
	})
}
