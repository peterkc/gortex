//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/storage"
)

var _ indexer.GenerationBuilderStore = (*store)(nil)
var _ indexer.ContractReservationStore = (*store)(nil)

// These are the existing consumer signatures, not a complete catalog claim.
var _ interface {
	SupportsShadowReplacementRetirement() bool
	EvictRepoForShadowReplacement(context.Context, string) (int, int, error)
	RetirePayloadGenerationSlice(context.Context, int64, func(int64) bool, time.Duration) error
	RetirePayloadGenerationQuantum(context.Context, int64, func(int64) bool) (storage.PayloadRetirementProgress, error)
	RetirePayloadGenerationQuantumFenced(context.Context, int64, func(int64) bool) (storage.PayloadRetirementProgress, error)
	MarkPayloadGenerationSuperseded(context.Context, int64) error
	SetFileMasks([]storage.FileMask) error
	SetEdgeSourceMasks([]storage.EdgeSourceMask) error
	SetNodeTombstones([]string) error
	SetNodeIdentityReplacements([]string) error
	BeginChainFoldHandle(context.Context, storage.ChainFoldRequest) (storage.ChainFoldHandle, error)
	BeginDerivedCorrectionHandle(context.Context, storage.DerivedCorrectionRequest) (storage.DerivedCorrectionHandle, error)
	FlattenGenerationChain(context.Context, []int64, int64) (storage.GenerationCopyCounts, error)
	Export(context.Context) ([]byte, error)
	Import(context.Context, []byte) error
} = (*store)(nil)

var _ interface {
	BeginRepositoryCleanup(context.Context, string) (storage.RepositoryCleanupIdentity, bool, error)
	ListRepositoryCleanupGenerations(context.Context, string) ([]int64, error)
	ListRepositoryCleanupOwners(context.Context) ([]storage.RepositoryCleanupIdentity, error)
	ReleaseRepositoryCleanupPublication(context.Context, storage.RepositoryCleanupIdentity) error
	RetirementCandidateShapes(context.Context, []int64) (map[int64]storage.RetirementCandidateShape, error)
	ReleaseRefViewGeneration(context.Context, string, int64) (bool, error)
	MarkUnreferencedRefViewGenerationSuperseded(context.Context, int64) (bool, error)
	CreateCleanupAttempt(context.Context, storage.CleanupEntry, string) error
	AdvanceCleanupAttempt(context.Context, storage.CleanupEntry, string) error
	UpgradeCleanupAttempt(context.Context, storage.CleanupEntry, string) (storage.CleanupEntry, error)
	GetCleanupAttempt(context.Context, string, string) (storage.CleanupEntry, error)
	DeleteCleanupAttempt(context.Context, string, string) error
	DeleteCompletedCleanupForRecovery(context.Context, string, string, string) error
	UpsertCleanupEntry(context.Context, storage.CleanupEntry) error
	GetCleanupEntry(context.Context, string) (storage.CleanupEntry, bool, error)
	ListCleanupEntries(context.Context) ([]storage.CleanupEntry, error)
	DeleteCleanupEntry(context.Context, string) error
	RebaseViewGeneration(context.Context, storage.RebaseViewGenerationRequest) error
} = (*catalog)(nil)

type lifecycleRefusalCall struct {
	name, capability string
	call             func() error
}

func emptyRefusalResult(t *testing.T, err error, values ...any) error {
	t.Helper()
	for _, value := range values {
		if value != nil && !reflect.ValueOf(value).IsZero() {
			t.Fatalf("unbuilt operation returned progress: %#v", value)
		}
	}
	return err
}

func lifecycleRefusals(t *testing.T, s *store, c *catalog, ctx context.Context, populated bool) []lifecycleRefusalCall {
	t.Helper()
	var id int64
	var key string
	var ids []int64
	var nodes []string
	var fileMasks []storage.FileMask
	var edgeMasks []storage.EdgeSourceMask
	var entry storage.CleanupEntry
	var cleanup storage.RepositoryCleanupIdentity
	var fold storage.ChainFoldRequest
	var correction storage.DerivedCorrectionRequest
	var rebase storage.RebaseViewGenerationRequest
	var encoded []byte
	if populated {
		id, key = 1, "R"
		ids, nodes = []int64{1, 1}, []string{"R:a", "R:a"}
		fileMasks = []storage.FileMask{{RepoPrefix: "R", FilePath: "a.go", Mode: storage.OwnershipReplace}}
		edgeMasks = []storage.EdgeSourceMask{{SourceID: "R:a", Mode: storage.OwnershipReplace}}
		entry = storage.CleanupEntry{CleanupID: "cleanup-R"}
		cleanup = storage.RepositoryCleanupIdentity{GraphID: "graph-R"}
		fold = storage.ChainFoldRequest{Chain: ids, To: 2, Owner: "R"}
		correction = storage.DerivedCorrectionRequest{GenerationID: 1, Pass: "pass", ToVersion: 1}
		encoded = []byte(`{"records":[1,1]}`)
	}
	inUse := func(int64) bool { t.Fatal("unbuilt retirement invoked inUse"); return true }
	return []lifecycleRefusalCall{
		{"EvictRepoForShadowReplacement", "retire", func() error {
			a, b, err := s.EvictRepoForShadowReplacement(ctx, key)
			return emptyRefusalResult(t, err, a, b)
		}},
		{"RetirePayloadGeneration", "retire", func() error { return s.RetirePayloadGeneration(ctx, id, inUse) }},
		{"RetirePayloadGenerationSlice", "retire", func() error { return s.RetirePayloadGenerationSlice(ctx, id, inUse, time.Second) }},
		{"RetirePayloadGenerationQuantum", "retire", func() error {
			v, err := s.RetirePayloadGenerationQuantum(ctx, id, inUse)
			return emptyRefusalResult(t, err, v)
		}},
		{"RetirePayloadGenerationQuantumFenced", "retire", func() error {
			v, err := s.RetirePayloadGenerationQuantumFenced(ctx, id, inUse)
			return emptyRefusalResult(t, err, v)
		}},
		{"FencePayloadGenerationRetirement", "retire", func() error { return s.FencePayloadGenerationRetirement(ctx, id, inUse) }},
		{"MarkPayloadGenerationSuperseded", "retire", func() error { return s.MarkPayloadGenerationSuperseded(ctx, id) }},
		{"BeginRepositoryCleanup", "cleanup", func() error {
			v, ok, err := c.BeginRepositoryCleanup(ctx, key)
			return emptyRefusalResult(t, err, v, ok)
		}},
		{"ListRepositoryCleanupGenerations", "cleanup", func() error {
			v, err := c.ListRepositoryCleanupGenerations(ctx, key)
			return emptyRefusalResult(t, err, v)
		}},
		{"ListRepositoryCleanupOwners", "cleanup", func() error { v, err := c.ListRepositoryCleanupOwners(ctx); return emptyRefusalResult(t, err, v) }},
		{"ReleaseRepositoryCleanupPublication", "cleanup", func() error { return c.ReleaseRepositoryCleanupPublication(ctx, cleanup) }},
		{"RetirementCandidateShapes", "retire", func() error { v, err := c.RetirementCandidateShapes(ctx, ids); return emptyRefusalResult(t, err, v) }},
		{"ReleaseRefViewGeneration", "retire", func() error { v, err := c.ReleaseRefViewGeneration(ctx, key, id); return emptyRefusalResult(t, err, v) }},
		{"MarkUnreferencedRefViewGenerationSuperseded", "retire", func() error {
			v, err := c.MarkUnreferencedRefViewGenerationSuperseded(ctx, id)
			return emptyRefusalResult(t, err, v)
		}},
		{"CreateCleanupAttempt", "cleanup", func() error { return c.CreateCleanupAttempt(ctx, entry, key) }},
		{"AdvanceCleanupAttempt", "cleanup", func() error { return c.AdvanceCleanupAttempt(ctx, entry, key) }},
		{"UpgradeCleanupAttempt", "cleanup", func() error { v, err := c.UpgradeCleanupAttempt(ctx, entry, key); return emptyRefusalResult(t, err, v) }},
		{"GetCleanupAttempt", "cleanup", func() error { v, err := c.GetCleanupAttempt(ctx, key, key); return emptyRefusalResult(t, err, v) }},
		{"DeleteCleanupAttempt", "cleanup", func() error { return c.DeleteCleanupAttempt(ctx, key, key) }},
		{"DeleteCompletedCleanupForRecovery", "cleanup", func() error { return c.DeleteCompletedCleanupForRecovery(ctx, key, key, key) }},
		{"UpsertCleanupEntry", "cleanup", func() error { return c.UpsertCleanupEntry(ctx, entry) }},
		{"GetCleanupEntry", "cleanup", func() error { v, ok, err := c.GetCleanupEntry(ctx, key); return emptyRefusalResult(t, err, v, ok) }},
		{"ListCleanupEntries", "cleanup", func() error { v, err := c.ListCleanupEntries(ctx); return emptyRefusalResult(t, err, v) }},
		{"DeleteCleanupEntry", "cleanup", func() error { return c.DeleteCleanupEntry(ctx, key) }},
		{"SetFileMasks", "delta", func() error { return s.SetFileMasks(fileMasks) }},
		{"SetEdgeSourceMasks", "delta", func() error { return s.SetEdgeSourceMasks(edgeMasks) }},
		{"SetNodeTombstones", "delta", func() error { return s.SetNodeTombstones(nodes) }},
		{"SetNodeIdentityReplacements", "delta", func() error { return s.SetNodeIdentityReplacements(nodes) }},
		{"BeginChainFoldHandle", "delta", func() error { v, err := s.BeginChainFoldHandle(ctx, fold); return emptyRefusalResult(t, err, v) }},
		{"BeginDerivedCorrectionHandle", "delta", func() error {
			v, err := s.BeginDerivedCorrectionHandle(ctx, correction)
			return emptyRefusalResult(t, err, v)
		}},
		{"FlattenGenerationChain", "delta", func() error { v, err := s.FlattenGenerationChain(ctx, ids, id); return emptyRefusalResult(t, err, v) }},
		{"RebaseViewGeneration", "delta", func() error { return c.RebaseViewGeneration(ctx, rebase) }},
		{"Export", "export", func() error { v, err := s.Export(ctx); return emptyRefusalResult(t, err, v) }},
		{"Import", "import", func() error {
			err := s.Import(ctx, encoded)
			if populated && string(encoded) != `{"records":[1,1]}` {
				t.Fatal("import mutated input")
			}
			return err
		}},
	}
}

func assertLifecycleRefusal(t *testing.T, name, capability string, err error) {
	t.Helper()
	var missing *notBuiltError
	var operation *lifecycleError
	if !errors.Is(err, errNotBuilt) || !errors.As(err, &missing) || missing.Capability != capability || !errors.As(err, &operation) || operation.Kind != unsupported || operation.Operation != name || !strings.Contains(err.Error(), "capability not built: "+capability) {
		t.Fatalf("%s did not return typed %s refusal: %v", name, capability, err)
	}
}

func TestLifecycleOperationsRefuseUnbuiltCapabilities(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "refusals", "V0"), "Kept")
	publishBuild(t, c, b, changesFor(b.Version))
	pin := mustPin(t, c)
	s := b.Store.(*store)
	before, highWater := catalogState(t, c), c.generationHighWater
	files := fileNames(t, c.root)
	pointer, err := os.ReadFile(filepath.Join(c.root, "current"))
	checkContract(t, err)
	for _, populated := range []bool{false, true} {
		label := "empty"
		if populated {
			label = "populated"
		}
		for _, call := range lifecycleRefusals(t, s, c, t.Context(), populated) {
			t.Run(label+"/"+call.name, func(t *testing.T) { assertLifecycleRefusal(t, call.name, call.capability, call.call()) })
		}
	}
	current, err := os.ReadFile(filepath.Join(c.root, "current"))
	checkContract(t, err)
	if before != catalogState(t, c) || highWater != c.generationHighWater || !reflect.DeepEqual(files, fileNames(t, c.root)) || string(current) != string(pointer) || s.Err() != nil || pin.Reader.GetNode("R:a").Name != "Kept" {
		t.Fatal("unbuilt operation changed retained publication, inventory, writer status or pinned payload")
	}
}

func TestLifecycleRefusalsSurviveHandleAndContextBoundaries(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "private-refusals", "V0"), "Kept")
	borrowed := c.primary.AtGenerationStore(b.attempt.record.Generation).(*store)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	checkContract(t, c.Close())
	for _, sample := range []struct {
		name string
		s    *store
		c    *catalog
		ctx  context.Context
	}{
		{"closed", borrowed, c, t.Context()},
		{"canceled", borrowed, c, canceled},
		{"nil", nil, nil, t.Context()},
	} {
		t.Run(sample.name, func(t *testing.T) {
			for _, call := range lifecycleRefusals(t, sample.s, sample.c, sample.ctx, true) {
				t.Run(call.name, func(t *testing.T) { assertLifecycleRefusal(t, call.name, call.capability, call.call()) })
			}
		})
	}
	reopened, err := openCatalog(c.root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	for _, call := range lifecycleRefusals(t, reopened.primary, reopened, t.Context(), true) {
		t.Run("reopen/"+call.name, func(t *testing.T) { assertLifecycleRefusal(t, call.name, call.capability, call.call()) })
	}
}

func TestShadowRetirementCapabilityRemainsUnavailable(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "retire-capability", "V0"), "Kept")
	for _, s := range []*store{c.primary, b.Store.(*store), nil} {
		if s.SupportsShadowReplacementRetirement() {
			t.Fatal("unbuilt shadow retirement advertised support")
		}
		a, b, err := s.EvictRepoForShadowReplacement(t.Context(), "R")
		assertLifecycleRefusal(t, "EvictRepoForShadowReplacement", "retire", emptyRefusalResult(t, err, a, b))
	}
}

func TestSparseBuildInputsReturnTypedDeltaRefusal(t *testing.T) {
	c := newCatalog(t)
	before := fileNames(t, c.root)
	for _, field := range []string{"parent", "masks"} {
		t.Run(field, func(t *testing.T) {
			req := requestFor(c, "sparse-"+field, "V0")
			if field == "parent" {
				req.Inputs.LowerViewFingerprint = "parent"
			} else {
				req.Inputs.MasksFingerprint = "masks"
			}
			b, err := c.Begin(t.Context(), req)
			assertLifecycleRefusal(t, "build", "delta", err)
			if b != nil || !reflect.DeepEqual(before, fileNames(t, c.root)) || c.generationHighWater != 0 {
				t.Fatal("refused sparse request allocated work")
			}
		})
	}
}
