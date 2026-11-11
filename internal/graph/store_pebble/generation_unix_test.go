//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestGenerationHandlePreservesCapabilities(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	primary := c.primary
	primary.AddNode(node("primary", "Primary", "p.go", "R", "go", graph.KindFunction))
	first := startBuild(t, c, requestFor(c, "generation-first", "v1"), "First")
	source := first.Store.(*store)
	id := source.ViewGeneration()
	if id <= 0 || id == primary.ViewGeneration() {
		t.Fatal("build has no distinct numeric identity", id)
	}
	borrowed := primary.AtGenerationStore(id).(*store)
	var _ graph.Store = borrowed
	var _ graph.Reader = borrowed
	var _ graph.FileMetaReader = borrowed
	var _ graph.ContractBoundaryReceiptReader = borrowed
	var _ graph.ContractInputStateReader = borrowed
	var _ graph.MutationReceiptStore = borrowed
	var _ graph.EdgePersister = borrowed
	if borrowed == source || !borrowed.borrowed || borrowed.baseCore != source.baseCore || borrowed.ViewGeneration() != id || borrowed.GetNode("primary") != nil || borrowed.GetNode("R:a").Name != "First" || borrowed.ResolveMutex() != source.ResolveMutex() {
		t.Fatal("borrow substituted primary or lost physical state")
	}
	if !source.SharesSymbolSearchCore(primary) || !borrowed.SharesSymbolSearchCore(source) || source.SymbolSearchCoreKey() != primary.SymbolSearchCoreKey() || borrowed.Path() != c.root {
		t.Fatal("generation handles lost one physical store identity")
	}
	checkContract(t, borrowed.Close())
	managedStore, err := primary.AtManagedGenerationStore(id)
	checkContract(t, err)
	managed := managedStore.(*store)
	checkContract(t, managed.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "a.go", ContentHash: "kept"}}))
	metas, err := borrowed.FileMetasForRepo("R")
	if err != nil || len(metas) != 1 || metas[0].ContentHash != "kept" {
		t.Fatal("borrow dropped metadata capability", metas, err)
	}
	checkContract(t, managed.Close())
	candidate, err := c.Seal(ctx, first)
	checkContract(t, err)
	for _, handle := range []*store{source, borrowed, managed, primary.AtGenerationStore(id).(*store)} {
		if err := handle.AddBatchChecked([]*graph.Node{node("late", "Late", "late.go", "R", "go", graph.KindFunction)}, nil); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
			t.Fatal("derived handle reopened a sealed generation", err)
		}
	}
	prepared, err := c.Prepare(ctx, candidate, changesFor(first.Version))
	checkContract(t, err)
	checkContract(t, prepared.Publish(ctx, 1))
	second := startBuild(t, c, requestFor(c, "generation-second", "v2"), "Second")
	newID := second.Store.(*store).ViewGeneration()
	if newID <= id || primary.AtGenerationStore(newID).GetNode("R:a").Name != "Second" {
		t.Fatal("new generation reused a numeric identity or selected old payload")
	}
	publishBuild(t, c, second, changesFor(second.Version))
	if primary.AtGenerationStore(id).GetNode("R:a").Name != "First" || primary.AtGenerationStore(newID).GetNode("R:a").Name != "Second" {
		t.Fatal("publication changed an old borrowed namespace")
	}
	pin := mustPin(t, c)
	if pin.Reader.(*store).ViewGeneration() != newID || !pin.Reader.(*store).SharesSymbolSearchCore(source) {
		t.Fatal("pin lost numeric or physical store identity")
	}
}

func TestNumericGenerationsSurviveRestartWithoutAdoptingPrivateWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	c, err := openCatalog(path, catalogOptions{})
	checkContract(t, err)
	var ids []int64
	for _, value := range []string{"first", "second", "third"} {
		b := startBuild(t, c, requestFor(c, value, value), value)
		ids = append(ids, b.Store.(*store).ViewGeneration())
		publishBuild(t, c, b, changesFor(b.Version))
	}
	orphan := startBuild(t, c, requestFor(c, "orphan", "orphan"), "orphan")
	orphanID := orphan.Store.(*store).ViewGeneration()
	oldPrimary := c.primary
	oldRevision := oldPrimary.PayloadInputRevision()
	checkContract(t, c.Close())
	c, err = openCatalog(path, catalogOptions{})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, c.Close()) })
	for i, value := range []string{"first", "second", "third"} {
		handle := c.primary.AtGenerationStore(ids[i]).(*store)
		if handle.ViewGeneration() != ids[i] || handle.GetNode("R:a").Name != value || !handle.borrowed {
			t.Fatal("restart lost exact historical generation", ids[i], handle.GetNode("R:a"))
		}
		checkContract(t, handle.Close())
	}
	if oldPrimary.SharesSymbolSearchCore(c.primary) || oldRevision == c.primary.PayloadInputRevision() {
		t.Fatal("restart reused a process-local source identity")
	}
	if _, err := c.primary.AtManagedGenerationStore(orphanID); err == nil {
		t.Fatal("restart adopted abandoned private work")
	}
	b := startBuild(t, c, requestFor(c, "new-owner", "new-owner"), "new")
	if b.Store.(*store).ViewGeneration() <= orphanID {
		t.Fatal("abandoned numeric generation was reused")
	}
}

func TestGenerationLookupRefusals(t *testing.T) {
	var absent *store
	if !absent.IsNilGenerationHandle() || absent.AtGenerationStore(0) != nil || absent.SymbolSearchCoreKey() != nil || absent.SharesSymbolSearchCore(absent) {
		t.Fatal("nil handle became a physical source")
	}
	if h, err := absent.AtManagedGenerationStore(1); h != nil || !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal("nil managed handle", h, err)
	}
	c := newCatalog(t)
	other := newCatalog(t)
	if c.primary.SharesSymbolSearchCore(other.primary) || c.primary.SharesSymbolSearchCore(c) {
		t.Fatal("unrelated values shared physical authority")
	}
	for _, id := range []int64{-1, 99} {
		if c.primary.AtGenerationStore(id) != nil {
			t.Fatal("invalid lookup substituted primary", id)
		}
	}
	for _, id := range []int64{-1, 0, 99} {
		if h, err := c.primary.AtManagedGenerationStore(id); h != nil || err == nil {
			t.Fatal("invalid managed lookup succeeded", id, h, err)
		}
	}
	b := startBuild(t, c, requestFor(c, "close", "v1"), "A")
	borrowed := c.primary.AtGenerationStore(b.Store.(*store).ViewGeneration()).(*store)
	checkContract(t, c.Close())
	if _, err := borrowed.PayloadInputRevisionContext(context.Background()); !errors.Is(err, pebble.ErrClosed) {
		t.Fatal("closed borrowed handle stayed live", err)
	}
	if h, err := borrowed.AtManagedGenerationStore(borrowed.ViewGeneration()); h != nil || err == nil {
		t.Fatal("closed owner granted managed handle", h, err)
	}
	checkContract(t, borrowed.Close())
	c.generationHighWater = math.MaxInt64
	if _, err := c.allocateGeneration(); err == nil {
		t.Fatal("generation counter wrapped")
	}
}

func TestGenerationIdentityCorruptionRefuses(t *testing.T) {
	for _, mutation := range []string{"zero", "duplicate", "wrong-version", "old-format"} {
		t.Run(mutation, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			c, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			a := startBuild(t, c, requestFor(c, "a", "v1"), "A")
			b := startBuild(t, c, requestFor(c, "b", "v2"), "B")
			record := b.attempt.record
			if mutation == "wrong-version" {
				publishBuild(t, c, b, changesFor(b.Version))
			}
			checkContract(t, c.Close())
			switch mutation {
			case "zero":
				record.Generation = 0
			case "duplicate":
				record.Generation = a.attempt.record.Generation
			case "wrong-version":
				record.Request.Inputs.Version.Version = "forged"
				raw, err := json.Marshal(record.Request)
				checkContract(t, err)
				record.InputDigest = digest(raw)
			case "old-format":
				record.Format = catalogFormat - 1
			}
			path := filepath.Join(root, "builds", digest([]byte(record.Request.Operation)), "attempt.json")
			checkContract(t, os.Remove(path))
			checkContract(t, writeSyncedJSON(path, record))
			if reopened, err := openCatalog(root, catalogOptions{}); err == nil {
				checkContract(t, reopened.Close())
				t.Fatal("corrupt generation identity opened")
			}
		})
	}
}

func TestGenerationRevisionsAndWriteObservations(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	b := startBuild(t, c, requestFor(c, "observations", "v1"), "A")
	s := b.Store.(*store)
	h := c.primary.AtGenerationStore(s.ViewGeneration()).(*store)
	before := h.PayloadInputRevision()
	primary := c.primary.PayloadInputRevision()
	global := c.primary.MutationRevision()
	mark := c.primary.WriteMark()
	checkContract(t, s.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "a.go", ContentHash: "new"}}))
	if h.PayloadInputRevision() == before || c.primary.PayloadInputRevision() != primary || c.primary.MutationRevision() <= global || c.primary.WriteMark().Transactions <= mark.Transactions {
		t.Fatal("native write clocks lost generation/core scope")
	}
	before = h.PayloadInputRevision()
	bad := workFixture("bad")
	bad.State = "invalid"
	if err := h.SetContractWork(ctx, []graph.ContractWork{bad}); err == nil || h.PayloadInputRevision() != before {
		t.Fatal("refused write advanced revision", err)
	}
	row := receiptFixture("a.go", "a")
	checkContract(t, h.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	if h.PayloadInputRevision() == before {
		t.Fatal("contract write did not advance generation revision")
	}
	before = h.PayloadInputRevision()
	checkContract(t, h.AddBatchChecked(nil, nil))
	if h.PayloadInputRevision() != before {
		t.Fatal("empty batch advanced revision")
	}
	a, d := h.AnnounceWrite(), c.primary.AnnounceWrite()
	if !s.WriteWanted() {
		t.Fatal("write intent not shared")
	}
	d()
	d()
	if !s.WriteWanted() {
		t.Fatal("one release cleared overlapping intent")
	}
	a()
	a()
	if s.WriteWanted() {
		t.Fatal("write intent leaked")
	}
	if c.primary.WriteMark().Available || s.WALWriteMark().Valid || s.ReaderWaitMark().VFS.Available || !reflect.DeepEqual(s.ReaderWaitMark().VFS, s.WriteMark()) || s.GenerationCorrectionEpoch(s.ViewGeneration()) != 0 {
		t.Fatal("unavailable SQL observations reported as measured")
	}
	checkContract(t, h.AwaitWarmupWAL(ctx))
	//nolint:staticcheck // Deliberately verify the nil-context refusal.
	if _, err := h.PayloadInputRevisionContext(nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal("nil revision context", err)
	}
	//nolint:staticcheck // Deliberately verify the nil-context refusal.
	if err := h.AwaitWarmupWAL(nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal("nil warmup context", err)
	}
	if _, err := (*store)(nil).PayloadInputRevisionContext(ctx); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal("nil revision handle", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.PayloadInputRevisionContext(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := h.AwaitWarmupWAL(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	checkContract(t, c.Close())
	if err := h.AwaitWarmupWAL(ctx); !errors.Is(err, pebble.ErrClosed) {
		t.Fatal("closed warmup succeeded", err)
	}
}

// Compile-time mirrors of the existing private consumer seams. No production
// interface is added: their declarations remain owned by the callers.
var (
	// internal/indexer.generationIdentity
	_ interface {
		ViewGeneration() int64
		SharesSymbolSearchCore(any) bool
	} = (*store)(nil)
	// internal/indexer.generationStoreSource
	_ interface{ AtGenerationStore(int64) graph.Store } = (*store)(nil)
	// internal/indexer.indexWriteObserver
	_ interface {
		SharesSymbolSearchCore(any) bool
		AnnounceWrite() func()
		WriteMark() storage.VFSIOMark
	} = (*store)(nil)
	// internal/indexer.warmupWALWaiter
	_ interface {
		SharesSymbolSearchCore(any) bool
		AwaitWarmupWAL(context.Context) error
	} = (*store)(nil)
	// internal/graphview.layerCacheSource
	_ interface {
		IsNilGenerationHandle() bool
		AtGenerationStore(int64) graph.Store
		GenerationCorrectionEpoch(int64) uint64
	} = (*store)(nil)
	// internal/graphview.contractPhysicalSource
	_ interface {
		SharesSymbolSearchCore(any) bool
		ViewGeneration() int64
	} = (*store)(nil)
	// internal/graphview.contractRegistrySource
	_ interface {
		SharesSymbolSearchCore(any) bool
		ViewGeneration() int64
		PayloadInputRevisionContext(context.Context) (storage.PayloadInputRevision, error)
		GenerationCorrectionEpoch(int64) uint64
	} = (*store)(nil)
	// internal/graphview.contractInputHandle
	_ interface {
		ViewGeneration() int64
		ContractInputStateContext(context.Context, string, string) (graph.ContractInputState, bool, error)
	} = (*store)(nil)
	// internal/mcp.outlineSource
	_ interface {
		MutationRevision() uint64
		SharesSymbolSearchCore(any) bool
	} = (*store)(nil)
	// internal/mcp.sourceWriteAnnouncer
	_ interface{ AnnounceWrite() func() } = (*store)(nil)
	// internal/mcp.storeSearchCoreKeyer
	_ interface{ SymbolSearchCoreKey() any } = (*store)(nil)
)
