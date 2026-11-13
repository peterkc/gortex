//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/storage"
)

// These exact existing indexer request signatures remain consumer-owned.
// The complete builder/catalog interfaces still need the remaining D2b/R work.
var _ interface {
	BeginPayloadGenerationStore(context.Context, storage.PayloadGenerationRequest) (int64, graph.Store, error)
	BeginPayloadGenerationStoreWithStatus(context.Context, storage.PayloadGenerationRequest) (int64, graph.Store, bool, error)
} = (*store)(nil)

func fullPayloadRequest() storage.PayloadGenerationRequest {
	return storage.PayloadGenerationRequest{
		OwnerKind: "dedicated_graph", GraphID: "graph-R", LayerID: "layer-R", CheckoutID: "checkout-R", GenerationKind: "dedicated",
		LowerViewFingerprint: "captured-lower", TreeOID: "tree-R", ProvenanceCommitOID: "commit-R", ConfigHash: "config-R",
		ExtractorVersions: `{"go":"1"}`, ResolverVersion: "resolver-1", DependencyRevision: "deps-1", CreatedAt: 1,
	}
}

func TestPayloadBeginCoalescesOnlyExactNamedBuildingRequests(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	id, handle, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if id <= 0 || handle == nil || adopted {
		t.Fatal("missing new native payload", id, adopted)
	}
	s := handle.(*store)
	var _ graphview.GenerationSourceHandle = s
	if !s.borrowed || !s.SharesSymbolSearchCore(c.primary) || s.ViewGeneration() != id {
		t.Fatal("request lost native handle identity or lifetime")
	}
	checkContract(t, s.AddBatchChecked([]*graph.Node{node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction)}, nil))
	req.CreatedAt = 99
	again, other, adopted, err := s.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if again != id || !adopted || other.GetNode("R:a") == nil || !other.(*store).borrowed {
		t.Fatal("exact repeat did not adopt native work", again, adopted)
	}
	if c.generations[id].record.Request.Inputs.PayloadRequest.CreatedAt != 1 {
		t.Fatal("repeat changed first creation time")
	}
	leader, owns, ready, err := s.JoinPayloadBuildFlightHandle(t.Context(), id, false)
	checkContract(t, err)
	if !owns || ready || leader == nil {
		t.Fatal("missing leader")
	}
	follower, owns, ready, err := other.(*store).JoinPayloadBuildFlightHandle(t.Context(), id, adopted)
	checkContract(t, err)
	if owns || ready || follower == nil {
		t.Fatal("adoption transferred build authority")
	}
	follower.Complete(errors.New("not owner"))
	if !s.PayloadBuildFlightActive(id) {
		t.Fatal("follower completed writer")
	}
	leader.Complete(nil)
	checkContract(t, follower.Wait(t.Context()))
	checkContract(t, other.(*store).Close())
	if s.GetNode("R:a") == nil {
		t.Fatal("managed close released native owner")
	}

	changes := []func(*storage.PayloadGenerationRequest){
		func(r *storage.PayloadGenerationRequest) { r.OwnerKind += "x" },
		func(r *storage.PayloadGenerationRequest) { r.GraphID += "x" },
		func(r *storage.PayloadGenerationRequest) { r.LayerID += "x" },
		func(r *storage.PayloadGenerationRequest) { r.CheckoutID += "x" },
		func(r *storage.PayloadGenerationRequest) { r.GenerationKind += "x" },
		func(r *storage.PayloadGenerationRequest) { r.LowerViewFingerprint += "x" },
		func(r *storage.PayloadGenerationRequest) { r.TreeOID += "x" },
		func(r *storage.PayloadGenerationRequest) { r.ProvenanceCommitOID += "x" },
		func(r *storage.PayloadGenerationRequest) { r.ConfigHash += "x" },
		func(r *storage.PayloadGenerationRequest) { r.ExtractorVersions += "x" },
		func(r *storage.PayloadGenerationRequest) { r.ResolverVersion += "x" },
		func(r *storage.PayloadGenerationRequest) { r.DependencyRevision += "x" },
	}
	ids := map[int64]bool{id: true}
	for i, change := range changes {
		changed := fullPayloadRequest()
		change(&changed)
		next, h, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), changed)
		checkContract(t, err)
		if next <= 0 || ids[next] || adopted || h == nil || h.GetNode("R:a") != nil {
			t.Fatal("different identity adopted work", i, next, adopted)
		}
		ids[next] = true
	}
}

func TestPayloadBeginUnnamedPublishedAndFailedNeverCoalesce(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	req.LayerID = ""
	first, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	second, _, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if first == second || adopted {
		t.Fatal("unnamed builds coalesced")
	}
	req = fullPayloadRequest()
	id, h, _, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	checkContract(t, h.(*store).AddBatchChecked([]*graph.Node{node("R:a", "A", "R/a.go", "R", "go", graph.KindFunction)}, nil))
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 2))
	next, fresh, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if next == id || adopted || fresh.GetNode("R:a") != nil || c.primary.AtGenerationStore(id).GetNode("R:a") == nil {
		t.Fatal("ready payload became editable or was reused", next, adopted)
	}
	c.generations[next].attempt.state.Store(failed)
	last, _, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if last == next || adopted {
		t.Fatal("failed writer was adopted")
	}
}

func TestPayloadBeginConcurrentRequestsShareOneAllocation(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	start := make(chan struct{})
	type result struct {
		id      int64
		adopted bool
		err     error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			id, _, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
			results <- result{id, adopted, err}
		})
	}
	close(start)
	wg.Wait()
	a, b := <-results, <-results
	checkContract(t, a.err)
	checkContract(t, b.err)
	if a.id != b.id || a.adopted == b.adopted || len(c.builds) != 1 {
		t.Fatal("check/allocate was not atomic", a, b, len(c.builds))
	}
}

func TestPayloadBeginRestartPreservesIdentityWithoutWriterTransfer(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "catalog")
	c, err := openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, c.Close()) }()
	req := fullPayloadRequest()
	id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	checkContract(t, c.Close())
	c, err = openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	got, h, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	checkContract(t, err)
	if got <= id || h == nil || adopted || c.primary.AtGenerationStore(id) != nil {
		t.Fatal("restart transferred private authority", got, adopted, err)
	}
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), got, 1))
	changed := req
	changed.DependencyRevision += "new"
	next, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), changed)
	checkContract(t, err)
	if next <= id {
		t.Fatal("restart reused numeric identity")
	}
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), next, 2))
	checkContract(t, c.Close())
	c, err = openCatalog(dir, catalogOptions{})
	checkContract(t, err)
	last, _, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), changed)
	checkContract(t, err)
	if last <= next || adopted || c.primary.AtGenerationStore(next) == nil {
		t.Fatal("restart reused ready generation", last, adopted)
	}
}

func TestPayloadBeginRefusalsHaveNoAllocationOrBoxedNil(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	invalid := []storage.PayloadGenerationRequest{req, req, req, req}
	invalid[0].OwnerKind = ""
	invalid[1].GenerationKind = ""
	invalid[2].BaseGenerationID = -1
	invalid[3].DependencyRevision = string([]byte{0xff})
	before, err := os.ReadDir(filepath.Join(c.root, "builds"))
	checkContract(t, err)
	for _, bad := range invalid {
		id, h, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), bad)
		if !errors.Is(err, storage.ErrCatalogInvalidValue) || id != 0 || h != nil || adopted {
			t.Fatal("invalid request accepted", id, adopted, err)
		}
	}
	if id, h, err := c.primary.BeginPayloadGenerationStore(cancelled, req); !errors.Is(err, context.Canceled) || id != 0 || h != nil {
		t.Fatal("canceled request", id, err)
	}
	//nolint:staticcheck // nil context is the rejected input under test.
	if id, h, _, err := c.primary.BeginPayloadGenerationStoreWithStatus(nil, req); !errors.Is(err, storage.ErrCatalogInvalidValue) || id != 0 || h != nil {
		t.Fatal("nil context accepted", err)
	}
	var missing *store
	if _, h, err := missing.BeginPayloadGenerationStore(t.Context(), req); !errors.Is(err, storage.ErrCatalogInvalidValue) || h != nil {
		t.Fatal("nil store accepted", err)
	}
	plain := newBase(t)
	if _, h, err := plain.BeginPayloadGenerationStore(t.Context(), req); !errors.Is(err, storage.ErrCatalogInvalidValue) || h != nil {
		t.Fatal("catalogless store accepted", err)
	}
	req.BaseGenerationID = 1
	_, h, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), req)
	var notBuilt *notBuiltError
	if !errors.As(err, &notBuilt) || notBuilt.Capability != "delta" || !errors.Is(err, errNotBuilt) || h != nil || adopted {
		t.Fatal("parent was approximated as full base", err)
	}
	after, err := os.ReadDir(filepath.Join(c.root, "builds"))
	checkContract(t, err)
	if c.generationHighWater != 0 || len(after) != len(before) {
		t.Fatal("rejection allocated work")
	}
	req = storage.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GenerationKind: "contract_analysis"}
	id, handle, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	if id <= 0 || handle == nil {
		t.Fatal("explicitly empty optional fingerprints rejected")
	}
	checkContract(t, c.Close())
	if _, h, err := c.primary.BeginPayloadGenerationStore(t.Context(), req); err == nil || h != nil {
		t.Fatal("closed owner accepted begin", err)
	}
}

func TestPayloadRequestCaptureAndCorruptRecordRefusal(t *testing.T) {
	c := newCatalog(t)
	req := fullPayloadRequest()
	id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), req)
	checkContract(t, err)
	record := c.generations[id].record
	if record.Request.Inputs.PayloadRequest == nil || *record.Request.Inputs.PayloadRequest != req {
		t.Fatal("request fields were not retained")
	}
	captured, _, err := captureBuildRequest(record.Request)
	checkContract(t, err)
	record.Request.Inputs.PayloadRequest.ConfigHash = "changed"
	if captured.Inputs.PayloadRequest.ConfigHash != req.ConfigHash {
		t.Fatal("capture retained caller's request pointer")
	}
	// Keep the outer digest consistent, isolating the request/native binding.
	raw, err := json.Marshal(record.Request)
	checkContract(t, err)
	record.InputDigest = digest(raw)
	legacy := requestFor(c, "legacy", "legacy")
	checkContract(t, c.Close())
	raw, err = json.Marshal(record)
	checkContract(t, err)
	nativeFixtureAuxiliary(t, c.root, catalogPebbleChange{Key: "a/attempt/" + digest([]byte(record.Request.Operation)), Value: raw})
	reopened, err := openCatalog(c.root, catalogOptions{})
	if err == nil {
		checkContract(t, reopened.Close())
		t.Fatal("corrupt request/native identity accepted")
	}
	// Direct native build digests stay byte-identical when this optional field
	// is absent; no old request identity is silently reinterpreted.
	raw, err = json.Marshal(legacy)
	checkContract(t, err)
	var decoded map[string]any
	checkContract(t, json.Unmarshal(raw, &decoded))
	inputs := decoded["inputs"].(map[string]any)
	if _, exists := inputs["payload_request"]; exists || !reflect.DeepEqual(legacy.Inputs.PayloadRequest, (*storage.PayloadGenerationRequest)(nil)) {
		t.Fatal("legacy identity gained a payload request")
	}
}

func TestPayloadAttemptRecordCapLeavesNoFinalRecord(t *testing.T) {
	c := newCatalog(t)
	record := attemptRecord{InputDigest: strings.Repeat("x", maxCatalogBytes)}
	raw, err := json.Marshal(record)
	checkContract(t, err)
	before := fileNames(t, c.root)
	err = c.writeMetadata(t.Context(), []catalogPebbleChange{{Key: "a/attempt/" + digest([]byte("oversize")), Value: raw}})
	var failure *lifecycleError
	if !errors.As(err, &failure) || failure.Kind != resourceCap {
		t.Fatal("oversized attempt did not refuse", err)
	}
	if !reflect.DeepEqual(before, fileNames(t, c.root)) {
		t.Fatal("oversized attempt created files")
	}
}
