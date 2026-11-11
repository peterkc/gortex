//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Exact mirrors of the consumer-owned native operation seams. The complete
// indexer builder/catalog assertions remain for the rest of D2.
var _ interface {
	JoinPayloadBuildFlightHandle(context.Context, int64, bool) (storage.PayloadBuildFlightHandle, bool, bool, error)
	PayloadBuildFlightActive(int64) bool
	PreparePayloadGenerationPublicationHandle(context.Context, int64) (storage.PreparedPayloadPublication, error)
	PublishPayloadGeneration(context.Context, int64, int64) error
	PublishPayloadGenerationWithInputWitness(context.Context, int64, int64, *storage.PayloadInputWitness) error
} = (*store)(nil)

func TestPayloadBuildFlightSharesNativeOwnerAndResult(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "native-flight", "flight"), "A")
	s := b.Store.(*store)
	id := s.ViewGeneration()
	leader, isLeader, ready, err := c.primary.JoinPayloadBuildFlightHandle(t.Context(), id, false)
	checkContract(t, err)
	if leader == nil || !isLeader || ready || !s.PayloadBuildFlightActive(id) {
		t.Fatal("missing native leader")
	}
	follower, isLeader, ready, err := s.JoinPayloadBuildFlightHandle(t.Context(), id, true)
	checkContract(t, err)
	if follower == nil || isLeader || ready {
		t.Fatal("did not join native flight")
	}
	follower.Complete(errors.New("not owner"))
	if !s.PayloadBuildFlightActive(id) {
		t.Fatal("follower released leader")
	}
	if err := c.Close(); !errors.Is(err, storage.ErrPayloadGenerationInUse) {
		t.Fatal("close released a live writer", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := follower.Wait(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !s.PayloadBuildFlightActive(id) {
		t.Fatal("follower cancellation removed flight")
	}
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done <- follower.Wait(ctx)
	}()
	want := errors.New("native build failed")
	leader.Complete(want)
	leader.Complete(nil)
	if err := <-done; !errors.Is(err, want) {
		t.Fatal(err)
	}
	if s.PayloadBuildFlightActive(id) {
		t.Fatal("completed flight retained")
	}
	next, isLeader, ready, err := s.JoinPayloadBuildFlightHandle(t.Context(), id, true)
	checkContract(t, err)
	if next == nil || !isLeader || ready {
		t.Fatal("new leader unavailable")
	}
	next.Complete(nil)
	if err := next.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 1))
	flight, isLeader, ready, err := s.JoinPayloadBuildFlightHandle(t.Context(), id, true)
	checkContract(t, err)
	if flight != nil || isLeader || !ready {
		t.Fatal("ready generation boxed a flight")
	}
}

func TestPayloadBuildFlightRefusalsDoNotGrantAuthority(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "flight-refusals", "flight"), "A")
	id := b.Store.(*store).ViewGeneration()
	for _, bad := range []int64{-1, 0, id + 1} {
		f, leader, ready, err := c.primary.JoinPayloadBuildFlightHandle(t.Context(), bad, false)
		if err == nil || f != nil || leader || ready {
			t.Fatal("accepted invalid flight", bad, err)
		}
	}
	plain := newBase(t)
	if f, _, _, err := plain.JoinPayloadBuildFlightHandle(t.Context(), id, false); err == nil || f != nil {
		t.Fatal("catalogless flight", err)
	}
	c.builds[b.Operation].state.Store(failed)
	if f, _, _, err := c.primary.JoinPayloadBuildFlightHandle(t.Context(), id, false); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) || f != nil {
		t.Fatal("failed attempt joined", err)
	}
	var missing *payloadBuildFlight
	if err := missing.Wait(t.Context()); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	missing.Complete(nil)
	c.builds[b.Operation].state.Store(building)
	checkContract(t, c.Close())
	if f, _, _, err := c.primary.JoinPayloadBuildFlightHandle(t.Context(), id, false); err == nil || f != nil {
		t.Fatal("closed owner joined", err)
	}
}

func TestPreparedPayloadPublicationSealsOnlyAtEffectAndReplays(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "catalog")
	c, err := openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, c.Close()) }()
	b := startBuild(t, c, requestFor(c, "native-publication", "v1"), "A")
	s := b.Store.(*store)
	id := s.ViewGeneration()
	p, err := s.PreparePayloadGenerationPublicationHandle(t.Context(), id)
	checkContract(t, err)
	if b.attempt.state.Load() != building {
		t.Fatal("preparation sealed payload")
	}
	checkContract(t, s.AddBatchChecked([]*graph.Node{node("R:later", "Later", "R/later.go", "R", "go", graph.KindFunction)}, nil))
	checkContract(t, p.Publish(t.Context(), 2))
	if len(c.manifest.Routes) != 0 || c.manifest.SealedGenerations[id].Generation != id {
		t.Fatal("publication invented route or lost generation")
	}
	if err := s.AddBatchChecked([]*graph.Node{node("R:late", "Late", "R/late.go", "R", "go", graph.KindFunction)}, nil); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal(err)
	}
	pointer := c.pointer
	checkContract(t, p.Publish(t.Context(), 3))
	if !reflect.DeepEqual(pointer, c.pointer) {
		t.Fatal("replay rewrote pointer")
	}
	checkContract(t, c.Close())
	c, err = openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 4))
	if !reflect.DeepEqual(pointer, c.pointer) {
		t.Fatal("restart replay rewrote pointer")
	}
	got := c.primary.AtGenerationStore(id)
	if got == nil || got.GetNode("R:later") == nil {
		t.Fatal("published physical generation unavailable")
	}
}

func TestPayloadPublicationWitnessCheckedAfterSealAndBeforeEffect(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "witness-publication", "v1"), "A")
	id := b.Store.(*store).ViewGeneration()
	witness, err := c.primary.CapturePayloadInputWitness(t.Context(), []int64{0})
	checkContract(t, err)
	before := c.pointer
	changed := false
	c.opts.faultHook = func(point string) error {
		if point == "payload_write" && !changed {
			changed = true
			c.primary.AddNode(node("R:changed", "Changed", "R/changed.go", "R", "go", graph.KindFunction))
		}
		return nil
	}
	err = c.primary.PublishPayloadGenerationWithInputWitness(t.Context(), id, 2, witness)
	if !errors.Is(err, storage.ErrPayloadInputChanged) || !changed {
		t.Fatal("late input accepted", err)
	}
	if !reflect.DeepEqual(before, c.pointer) {
		t.Fatal("stale witness changed pointer")
	}
	c.opts.faultHook = nil
	fresh, err := c.primary.CapturePayloadInputWitness(t.Context(), []int64{0})
	checkContract(t, err)
	checkContract(t, c.primary.PublishPayloadGenerationWithInputWitness(t.Context(), id, 2, fresh))
	pointer := c.pointer
	c.primary.AddNode(node("R:another", "Another", "R/another.go", "R", "go", graph.KindFunction))
	checkContract(t, c.primary.PublishPayloadGenerationWithInputWitness(t.Context(), id, 2, fresh))
	if !reflect.DeepEqual(pointer, c.pointer) {
		t.Fatal("durable replay rechecked changed input")
	}
}

func TestPayloadPublicationRefusesInvalidWitnessAndRunningProducer(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "producer-publication", "v1"), "A")
	s := b.Store.(*store)
	id := s.ViewGeneration()
	checkContract(t, s.SetProducerState(storage.ProducerCompleteness{Producer: "extra", State: storage.ProducerStateBuilding}))
	before := c.pointer
	if err := s.PublishPayloadGeneration(t.Context(), id, 1); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatal(err)
	}
	if b.attempt.state.Load() != building || s.Err() != nil {
		t.Fatal("producer refusal poisoned writer")
	}
	checkContract(t, s.SetProducerState(storage.ProducerCompleteness{Producer: "extra", State: storage.ProducerStateComplete}))
	other := newCatalog(t)
	foreign, err := other.primary.CapturePayloadInputWitness(t.Context(), []int64{0})
	checkContract(t, err)
	valid, err := c.primary.CapturePayloadInputWitness(t.Context(), []int64{0})
	checkContract(t, err)
	zero := storage.NewPayloadInputWitness(c.identity.id, 0, nil)
	duplicate := storage.NewPayloadInputWitness(c.identity.id, 0, []storage.PayloadInputWitnessRevision{valid.Revision(0), valid.Revision(0)})
	for _, w := range []*storage.PayloadInputWitness{nil, foreign, zero, duplicate} {
		if err := s.PublishPayloadGenerationWithInputWitness(t.Context(), id, 1, w); !errors.Is(err, storage.ErrPayloadInputChanged) {
			t.Fatal("invalid witness accepted", err)
		}
		if !reflect.DeepEqual(before, c.pointer) {
			t.Fatal("rejected witness changed pointer")
		}
	}
	checkContract(t, s.PublishPayloadGenerationWithInputWitness(t.Context(), id, 1, valid))
	for _, bad := range []int64{-1, 0, id + 1} {
		p, err := s.PreparePayloadGenerationPublicationHandle(t.Context(), bad)
		if err == nil || p != nil {
			t.Fatal("invalid preparation boxed result", bad, err)
		}
	}
	var absent *preparedGenerationPublication
	if err := absent.Publish(t.Context(), 1); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
}

func TestNativeSealRefusesAnyRunningProducer(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "unlisted-producer", "v1"), "A")
	checkContract(t, b.Store.(*store).SetProducerState(storage.ProducerCompleteness{Producer: "unlisted", State: storage.ProducerStateBuilding}))
	if _, err := c.Seal(t.Context(), b); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatal("seal accepted running unlisted producer", err)
	}
	if len(c.manifest.SealedGenerations) != 0 {
		t.Fatal("failed seal became published")
	}
}

func TestLightScansUseSelectedHeadersWithoutMetadata(t *testing.T) {
	c := newCatalog(t)
	b, err := c.Begin(t.Context(), requestFor(c, "light-selected", "v1"))
	checkContract(t, err)
	s := b.Store.(*store)
	s.AddNode(node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction))
	s.AddNode(node("R:b", "B", "R/b.go", "R", "go", graph.KindType))
	calls := &graph.Edge{From: "R:a", To: "R:b", Kind: graph.EdgeCalls, FilePath: "R/a.go", Line: 7, Confidence: 0.75, ConfidenceLabel: "exact", Origin: "parser", Tier: "structural", CrossRepo: false, Meta: map[string]any{"opaque": "large"}}
	refs := &graph.Edge{From: "R:a", To: "dep::outside", Kind: graph.EdgeReferences, Line: 9, Meta: map[string]any{"opaque": "ref"}}
	s.AddBatch(nil, []*graph.Edge{calls, refs})
	c.primary.AddNode(node("P:decoy", "Primary", "p.go", "P", "go", graph.KindType))
	_ = startBuild(t, c, requestFor(c, "light-sibling", "v2"), "Sibling")
	borrowed := c.primary.AtGenerationStore(s.ViewGeneration()).(*store)
	nodes := borrowed.AllNodesLight()
	wantIDs(t, nodes, "R:a", "R:b")
	for _, n := range nodes {
		if n.Meta != nil || n.AbsoluteFilePath != "" || n.Stub || !n.FetchedAt.IsZero() {
			t.Fatal(n)
		}
	}
	got := borrowed.AllEdgesLight(graph.EdgeCalls, graph.EdgeCalls, "")
	want := *calls
	want.Meta = nil
	if len(got) != 1 || !reflect.DeepEqual(got[0], &want) {
		t.Fatal(got)
	}
	if got := borrowed.AllEdgesLight(""); got != nil {
		t.Fatal(got)
	}
	if got := borrowed.AllEdgesLight(graph.EdgeImplements); got != nil {
		t.Fatal(got)
	}
	if got := borrowed.AllEdgesLight(); len(got) != 2 {
		t.Fatal(got)
	}
	candidate, err := c.Seal(t.Context(), b)
	checkContract(t, err)
	p, err := c.Prepare(t.Context(), candidate, publicationChanges{Routes: map[string]versionRef{}, Records: map[string]catalogRecord{}})
	checkContract(t, err)
	checkContract(t, p.Publish(t.Context(), 1))
	mapped := c.primary.AtGenerationStore(s.ViewGeneration()).(*store)
	wantIDs(t, mapped.AllNodesLight(), "R:a", "R:b")
	if len(mapped.AllEdgesLight()) != 2 {
		t.Fatal("sealed light edges missing")
	}
	// Corrupt only opaque metadata. Header projections still work without it.
	corruptNativeMeta(t, s, "R:a")
	r := baseRows{s.db}
	eid, err := r.lookupEdge(calls)
	checkContract(t, err)
	raw, err := r.get(numberKey('E', eid))
	checkContract(t, err)
	words, _, err := decodeFields(raw, 16, 1)
	checkContract(t, err)
	checkContract(t, s.db.Set(numberKey('E', eid), encodeFields(words, "corrupt metadata"), pebble.Sync))
	wantIDs(t, s.AllNodesLight(), "R:a", "R:b")
	if got := s.AllEdgesLight(graph.EdgeCalls); len(got) != 1 || !reflect.DeepEqual(got[0], &want) {
		t.Fatal(got)
	}
}

func TestLightEdgeFilteredScanSkipsUnselectedCorruptPayload(t *testing.T) {
	s, err := openBase(filepath.Join(t.TempDir(), "base"))
	checkContract(t, err)
	t.Cleanup(func() {
		if err := s.Close(); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Error("missing retained corruption", err)
		}
	})
	calls := &graph.Edge{From: "R:a", To: "dep::target", Kind: graph.EdgeCalls, Confidence: 1, CrossRepo: true}
	s.AddNode(node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction))
	s.AddBatch(nil, []*graph.Edge{calls, {From: "R:a", To: "dep::other", Kind: graph.EdgeReferences}})
	r := baseRows{s.db}
	other, err := r.lookupEdge(&graph.Edge{From: "R:a", To: "dep::other", Kind: graph.EdgeReferences})
	checkContract(t, err)
	checkContract(t, s.db.Set(numberKey('E', other), []byte("bad header"), pebble.Sync))
	if got := s.AllEdgesLight(graph.EdgeCalls); len(got) != 1 || !reflect.DeepEqual(got[0], calls) {
		t.Fatal(got)
	}
	panicked := false
	func() { defer func() { panicked = recover() != nil }(); s.AllEdgesLight() }()
	if !panicked {
		t.Fatal("corrupt selected header returned partial success")
	}
}

func TestPhysicalPayloadPublicationPreservesSelectedRoutes(t *testing.T) {
	c := newCatalog(t)
	old := startBuild(t, c, requestFor(c, "physical-old", "old"), "Old")
	publishBuild(t, c, old, changesFor(old.Version))
	pin := mustPin(t, c)
	next := startBuild(t, c, requestFor(c, "physical-next", "next"), "Next")
	id := next.Store.(*store).ViewGeneration()
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 2))
	if c.manifest.Routes["checkout-A"] != old.Version || len(c.manifest.Versions) != 1 {
		t.Fatal("physical publication changed selected vector")
	}
	current, err := c.Open(t.Context(), "checkout-A")
	checkContract(t, err)
	defer func() { checkContract(t, current.Release()) }()
	if current.Reader.GetNode("R:a").Name != "Old" || pin.Reader.GetNode("R:a").Name != "Old" {
		t.Fatal("physical publication replaced selected payload")
	}
	if c.primary.AtGenerationStore(id).GetNode("R:a").Name != "Next" {
		t.Fatal("new ready physical payload unavailable")
	}
}

func TestPayloadPublicationLostReplyReplaysBeforeWitnessFreshness(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "adapter-lost-reply", "v1"), "A")
	id := b.Store.(*store).ViewGeneration()
	witness, err := c.primary.CapturePayloadInputWitness(t.Context(), []int64{0})
	checkContract(t, err)
	c.opts.faultHook = func(point string) error {
		if point == "pointer_replace" {
			return errors.New("lost reply")
		}
		return nil
	}
	if err := c.primary.PublishPayloadGenerationWithInputWitness(t.Context(), id, 1, witness); err == nil {
		t.Fatal("fault acknowledged")
	}
	c.opts.faultHook = nil
	checkContract(t, c.Recover(t.Context()))
	pointer := c.pointer
	c.primary.AddNode(node("R:new-input", "New", "R/new.go", "R", "go", graph.KindFunction))
	checkContract(t, c.primary.PublishPayloadGenerationWithInputWitness(t.Context(), id, 1, witness))
	if !reflect.DeepEqual(pointer, c.pointer) {
		t.Fatal("lost reply replay published again")
	}
}

func TestPayloadAdaptersRefuseStaleOwnersAndInvalidCalls(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	c, err := openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	b := startBuild(t, c, requestFor(c, "adapter-stale", "v1"), "A")
	id := b.Store.(*store).ViewGeneration()
	p, err := c.primary.PreparePayloadGenerationPublicationHandle(t.Context(), id)
	checkContract(t, err)
	if err := p.Publish(t.Context(), -1); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.primary.PreparePayloadGenerationPublicationHandle(canceled, id); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := p.Publish(canceled, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	plain := newBase(t)
	if p, err := plain.PreparePayloadGenerationPublicationHandle(t.Context(), id); p != nil || !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	checkContract(t, c.Close())
	if err := p.Publish(t.Context(), 1); err == nil {
		t.Fatal("old owner published")
	}
	c, err = openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, c.Close()) }()
	if f, _, _, err := c.primary.JoinPayloadBuildFlightHandle(t.Context(), id, true); f != nil || err == nil {
		t.Fatal("abandoned private flight adopted", err)
	}
	if err := c.primary.PublishPayloadGeneration(t.Context(), id, 1); err == nil {
		t.Fatal("abandoned private publication adopted")
	}
}

func TestFirstMapRefusesUnlistedRunningProducer(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "map-unlisted-running", "v1"), "A")
	candidate := sealBuild(t, c, b)
	dir := filepath.Join(c.root, "objects", candidate.reference.Seal)
	payload, err := openBase(filepath.Join(dir, "graph"))
	checkContract(t, err)
	checkContract(t, payload.SetProducerState(storage.ProducerCompleteness{Producer: "unlisted", State: storage.ProducerStateBuilding}))
	checkContract(t, payload.Close())
	candidate.reference = rewriteTestSeal(t, c, candidate.reference, func(seal *baseSeal) {
		files, err := payloadInventory(dir)
		checkContract(t, err)
		seal.Files = files
		// This reference is self-consistent, so producer state is the refusal.
		payload, err := openSealedBase(filepath.Join(dir, "graph"))
		checkContract(t, err)
		namespaces, err := sealedSidecarInventory(t.Context(), baseRows{payload.db})
		checkContract(t, err)
		checkContract(t, payload.Close())
		seal.Namespaces = namespaces
	})
	if err := c.validateSeal(candidate.reference); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatal("map accepted unlisted running producer", err)
	}
}
