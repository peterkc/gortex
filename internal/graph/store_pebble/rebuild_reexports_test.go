package store_pebble

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildReexportsFailureCleanup(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	v := b.RebuildView()
	seed := &graph.Node{ID: "r/main.ts", Kind: graph.KindFile, FilePath: "r/main.ts", RepoPrefix: "r"}
	b.AddNode(seed)
	prefix := []byte{familyEdge, rebuildReexportColumn}
	assertClean := func() {
		t.Helper()
		if err := pendingVisit(ctx, b.pending, prefix, func(row) error { return errors.New("left a scratch row") }); err != nil {
			t.Fatal(err)
		}
		n, err := v.Node(ctx, seed.ID)
		if err != nil || n == nil || n.FilePath != seed.FilePath {
			t.Fatalf("scratch cleanup changed input: %v, %v", n, err)
		}
	}
	withClosure := func(consume func(*RebuildImportClosure) error) (RebuildReexportStats, error) {
		return v.WithImportClosure(ctx, nil, func(string) bool { return false }, path.Dir, consume)
	}
	bad := pendingEdgeKey(&graph.Edge{From: seed.ID, To: "target.ts", Kind: graph.EdgeReExports})
	if err := b.pending.Set(bad, []byte("corrupt"), pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	stats, err := withClosure(func(*RebuildImportClosure) error {
		t.Error("consumed closure after a corrupt saved edge")
		return nil
	})
	if !errors.Is(err, ErrRebuildReexports) || !errors.Is(err, ErrRebuildView) || stats != (RebuildReexportStats{}) {
		t.Fatalf("corrupt saved edge = %+v, %v", stats, err)
	}
	assertClean()
	if err := b.pending.Delete(bad, pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	refuse := errors.New("guard refused to consume closure")
	var expired *RebuildImportClosure
	stats, err = withClosure(func(c *RebuildImportClosure) error {
		expired = c
		if found, err := c.Reachable(ctx, seed.FilePath, "r"); !found || err != nil {
			t.Errorf("completed result unavailable: %t, %v", found, err)
		}
		return refuse
	})
	if !errors.Is(err, ErrRebuildReexports) || !errors.Is(err, refuse) || stats != (RebuildReexportStats{}) {
		t.Fatalf("consumer refusal = %+v, %v", stats, err)
	}
	assertClean()
	if expired == nil {
		t.Fatal("callback did not receive the completed result")
	}
	if found, err := expired.Reachable(ctx, seed.FilePath, "r"); found || !errors.Is(err, ErrRebuildReexports) {
		t.Fatalf("expired result = %t, %v", found, err)
	}
	flushed := b.pending.Metrics().Levels[0].TableBytesFlushed
	stats, err = withClosure(func(*RebuildImportClosure) error { return nil })
	if err != nil || stats.Directories != 1 {
		t.Fatalf("fresh pass after refusal = %+v, %v", stats, err)
	}
	if after := b.pending.Metrics().Levels[0].TableBytesFlushed; after != flushed {
		t.Fatalf("small import closure flushed pending table bytes: before=%d, after=%d", flushed, after)
	}
	assertClean()
}

func TestRebuildReexportsScratchByteLimit(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	v := b.RebuildView()
	b.AddBatch([]*graph.Node{
		{ID: "a", Kind: graph.KindFunction, FilePath: "a/a.ts"},
		{ID: "b", Kind: graph.KindFunction, FilePath: "b/b.ts"},
	}, []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeImports}})

	// Scratch keys use a three-byte prefix and two terminator bytes per
	// field. There is one 19-byte import, 19 bytes each for seen and
	// frontier, and a 14-byte directory. Placement is read on demand.
	const load = 19
	const frontier = load + 2*19
	const total = frontier + 14
	for _, limit := range []uint64{load - 1, frontier - 1, total - 1} {
		consumed := false
		stats, err := v.withImportClosure(ctx, nil, func(string) bool { return false }, path.Dir, func(*RebuildImportClosure) error {
			consumed = true
			return nil
		}, limit)
		if !errors.Is(err, ErrRebuildReexports) || !strings.Contains(err.Error(), "import closure scratch byte limit exceeded") {
			t.Fatalf("limit %d: want import closure scratch refusal, got %v", limit, err)
		}
		if consumed || stats != (RebuildReexportStats{}) {
			t.Fatalf("limit %d returned partial closure: consumed=%t stats=%+v", limit, consumed, stats)
		}
		if found, err := hasReexportKey(b.pending, []byte{familyEdge, rebuildReexportColumn}); found || err != nil {
			t.Fatalf("limit %d left the scratch lease: %t, %v", limit, found, err)
		}
	}
	stats, err := v.withImportClosure(ctx, nil, func(string) bool { return false }, path.Dir, func(c *RebuildImportClosure) error {
		if found, err := c.Reachable(ctx, "a/a.ts", "b"); !found || err != nil {
			t.Fatalf("exact budget lost reachable directory: %t, %v", found, err)
		}
		return nil
	}, total)
	if err != nil || stats.ScratchBytes != total || stats.Directories != 1 || stats.Rounds != 1 {
		t.Fatalf("exact budget = %+v, %v", stats, err)
	}
}

func TestRebuildReexportsProductionScratchLimit(t *testing.T) {
	// Production disables WAL. Enable it only in this private fixture so
	// BytesIn records even writes hidden by the deferred range cleanup.
	opts := pendingOptions(nil)
	opts.DisableWAL = false
	db, err := pebble.Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	b := &BuildStore{pending: db}
	v := b.RebuildView()
	// One import has a 64 MiB target path plus its short caller and
	// delimiters. Seed only N to avoid a second huge F key.
	n := &graph.Node{ID: "a", Kind: graph.KindFunction, FilePath: strings.Repeat("a", 64<<20)}
	raw, err := encodeNode(n)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set(pendingNodeKey(n.ID), raw, pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	// The recorder path supplies the caller when the source node is absent.
	b.AddEdge(&graph.Edge{From: "caller", To: n.ID, FilePath: "src/main.ts", Kind: graph.EdgeImports})
	if err := v.mutationError(); err != nil {
		t.Fatal(err)
	}
	before := db.Metrics().WAL.BytesIn
	if before == 0 {
		t.Fatal("fixture WAL logical bytes not counted")
	}
	consumed := false
	stats, err := v.WithImportClosure(t.Context(), nil, func(string) bool { return false }, path.Dir, func(*RebuildImportClosure) error {
		consumed = true
		return nil
	})
	if !errors.Is(err, ErrRebuildReexports) || !strings.Contains(err.Error(), "import closure scratch byte limit exceeded") {
		t.Fatalf("production scratch limit: want refusal, got %v", err)
	}
	if consumed || stats != (RebuildReexportStats{}) {
		t.Fatalf("production scratch limit returned partial closure: consumed=%t stats=%+v", consumed, stats)
	}
	// Only the fixed-size lease marker and range tombstone may be written.
	// Leave room for batch framing, but not for the refused import.
	if delta := db.Metrics().WAL.BytesIn - before; delta >= 1<<20 {
		t.Fatalf("production scratch refusal wrote %d logical bytes", delta)
	}
}

func TestRebuildReexportsEnqueueRefusesBeforeWrite(t *testing.T) {
	b := newBuild(t, FullProfile)
	// Two 9-byte keys (three-byte prefix and two one-letter fields with
	// terminators) exceed a 17-byte budget by one byte.
	p := reexportPass{db: b.pending, remaining: 17}
	if err := p.enqueue(reexportFrontier, "a", "b"); err == nil || !strings.Contains(err.Error(), "import closure scratch byte limit exceeded") {
		t.Fatalf("enqueue: want scratch refusal, got %v", err)
	}
	// Check before any lease cleanup could hide a committed pair.
	for _, column := range []byte{reexportSeen, reexportFrontier} {
		if found, err := hasReexportKey(b.pending, reexportKey(column, "a", "b")); found || err != nil {
			t.Fatalf("refused enqueue wrote column %d: %t, %v", column, found, err)
		}
	}
}

func TestRebuildReexportsScratchTracksImports(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	// The two actual endpoints, one import, and many unrelated locals
	// all have placement data. Only the import should consume scratch.
	b.AddBatch([]*graph.Node{
		{ID: "a", Kind: graph.KindFunction, FilePath: "a/a.ts"},
		{ID: "b", Kind: graph.KindFunction, FilePath: "b/b.ts"},
	}, []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeImports}})
	for i := range 1024 {
		b.AddNode(&graph.Node{ID: fmt.Sprintf("local-%04d", i), Kind: graph.KindLocal, FilePath: "a/a.ts"})
	}
	v := b.RebuildView()
	// A 19-byte import, two 19-byte visits (seen and frontier), and
	// a 14-byte directory. This must fit regardless of node count.
	const budget = 71
	stats, err := v.withImportClosure(ctx, nil, func(string) bool { return false }, path.Dir, func(c *RebuildImportClosure) error {
		found, err := c.Reachable(ctx, "a/a.ts", "b")
		if !found || err != nil {
			t.Fatalf("small import closure lost target: %t, %v", found, err)
		}
		return nil
	}, budget)
	if err != nil || stats.ScratchBytes != budget {
		t.Fatalf("small import closure exceeded exact scratch budget: %+v, %v", stats, err)
	}
	// Four distinct file pairs of 19 bytes each exceed 71 in the
	// loading pass alone. The callback must not see a partial closure.
	for _, id := range []string{"c", "d", "e"} {
		b.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, FilePath: id + "/" + id + ".ts"})
		b.AddEdge(&graph.Edge{From: "a", To: id, Kind: graph.EdgeImports})
	}
	consumed := false
	stats, err = v.withImportClosure(ctx, nil, func(string) bool { return false }, path.Dir, func(*RebuildImportClosure) error {
		consumed = true
		return nil
	}, budget)
	if !errors.Is(err, ErrRebuildReexports) || !strings.Contains(err.Error(), "import closure scratch byte limit exceeded") {
		t.Fatalf("many imports: want scratch refusal, got %v", err)
	}
	if consumed || stats != (RebuildReexportStats{}) {
		t.Fatalf("many imports returned partial closure: consumed=%t stats=%+v", consumed, stats)
	}
}
