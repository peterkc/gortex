//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func primaryReceipt(t *testing.T, c *catalog, path, fingerprint string) graph.ContractBoundaryReceipt {
	t.Helper()
	ctx := context.Background()
	row := receiptFixture(path, fingerprint)
	checkContract(t, c.primary.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	checkContract(t, c.primary.AcceptContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	actual, _, err := c.primary.ContractBoundaryReceiptContext(ctx, row.RepoPrefix, row.CheckoutID, path)
	checkContract(t, err)
	return *actual
}
func TestContractReceiptSourcesCarryExactUnionAndRetag(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	accepted := primaryReceipt(t, c, "a.go", "old")
	staged := receiptFixture("a.go", "pending")
	staged.LookupKeys = []string{"new-key"}
	checkContract(t, c.primary.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{staged}))
	capture, _, err := c.primary.ContractBoundaryReceiptContext(ctx, "R", "", "a.go")
	checkContract(t, err)
	b, err := c.Begin(ctx, requestFor(c, "carry", "V1"))
	checkContract(t, err)
	s := b.Store.(*store)
	sources := []graph.ContractBoundaryReceiptSource{{GenerationID: 0, Receipt: *capture, TargetCheckoutID: "new-actor"}}
	checkContract(t, s.SetContractBoundaryReceiptsWithSourcesContext(ctx, nil, sources))
	row, known, err := s.ContractBoundaryReceiptContext(ctx, "R", "new-actor", "a.go")
	checkContract(t, err)
	if !known || row == nil || !row.Carried || row.CarriedFromGeneration != 0 || row.CarriedFromCheckoutID != "" || row.CheckoutID != "new-actor" || row.Previous == nil || !row.Previous.Carried || row.Previous.Fingerprint != accepted.Fingerprint {
		t.Fatalf("carried=%+v", row)
	}
	for _, key := range []string{accepted.LookupKeys[0], "new-key"} {
		rows, err := s.ContractBoundaryReceiptsForLookupKeysContext(ctx, []string{key}, 10)
		checkContract(t, err)
		if len(rows) != 1 || rows[0].CheckoutID != "new-actor" {
			t.Fatalf("lost pending union %q: %+v", key, rows)
		}
	}
	before := sidecarsForTest(t, s)
	publishBuild(t, c, b, changesFor(b.Version))
	mapped := c.primary.AtGenerationStore(s.ViewGeneration()).(*store)
	if !reflect.DeepEqual(before, sidecarsForTest(t, mapped)) {
		t.Fatal("dense copy changed carried authority")
	}
	got, _, err := mapped.ContractBoundaryReceiptContext(ctx, "R", "new-actor", "a.go")
	checkContract(t, err)
	if !reflect.DeepEqual(row, got) {
		t.Fatal("sealed retag/provenance changed")
	}
	if err := mapped.SetContractBoundaryReceiptsWithSourcesContext(ctx, nil, nil); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatalf("sealed source write=%v", err)
	}
}
func TestContractReceiptSourceRefusalsLeaveNoPartialWrite(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	a := primaryReceipt(t, c, "a.go", "a")
	z := primaryReceipt(t, c, "z.go", "z")
	b, err := c.Begin(ctx, requestFor(c, "carry-refusal", "V1"))
	checkContract(t, err)
	s := b.Store.(*store)
	good := graph.ContractBoundaryReceiptSource{GenerationID: 0, Receipt: a, TargetCheckoutID: "actor"}
	for _, kind := range []string{"changed", "same-generation", "negative-generation", "unknown-generation", "duplicate", "destination"} {
		t.Run(kind, func(t *testing.T) {
			sources := []graph.ContractBoundaryReceiptSource{good}
			bad := graph.ContractBoundaryReceiptSource{GenerationID: 0, Receipt: z, TargetCheckoutID: "actor"}
			switch kind {
			case "changed":
				bad.Receipt.Fingerprint = "changed"
			case "same-generation":
				bad.GenerationID = s.ViewGeneration()
			case "negative-generation":
				bad.GenerationID = -1
			case "unknown-generation":
				bad.GenerationID = 9999
			case "duplicate":
				bad = good
			case "destination":
				existing := z
				existing.CheckoutID = "actor"
				checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{existing}))
			}
			sources = append(sources, bad)
			before := sidecarsForTest(t, s)
			if err := s.SetContractBoundaryReceiptsWithSourcesContext(ctx, nil, sources); err == nil || s.Err() != nil || !reflect.DeepEqual(before, sidecarsForTest(t, s)) {
				t.Fatalf("%s refusal=%v retained=%v", kind, err, s.Err())
			}
		})
	}
	if err := c.primary.SetContractBoundaryReceiptsWithSourcesContext(ctx, nil, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("primary carry=%v", err)
	}
	cancel, stop := context.WithCancel(ctx)
	stop()
	if err := s.SetContractBoundaryReceiptsWithSourcesContext(cancel, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled carry=%v", err)
	}
}
func TestContractStateReceiptAndSourceCASIsAtomic(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	row := primaryReceipt(t, c, "a.go", "a")
	b, err := c.Begin(ctx, requestFor(c, "combined-carry", "V1"))
	checkContract(t, err)
	s := b.Store.(*store)
	state := graph.ContractInputState{RepoPrefix: "R", CheckoutID: "actor", InputVersion: "v", InputFingerprint: "f", Accepted: true}
	sources := []graph.ContractBoundaryReceiptSource{{GenerationID: 0, Receipt: row, TargetCheckoutID: "actor"}}
	wrong := state
	wrong.InputFingerprint = "wrong"
	before := sidecarsForTest(t, s)
	if err := s.SetContractInputStateWithWorkReceiptsAndSourcesContext(ctx, &wrong, state, nil, nil, sources); !errors.Is(err, storage.ErrCatalogStaleGuard) || s.Err() != nil || !reflect.DeepEqual(before, sidecarsForTest(t, s)) {
		t.Fatalf("atomic CAS=%v", err)
	}
	checkContract(t, s.SetContractInputStateWithWorkReceiptsAndSourcesContext(ctx, nil, state, nil, nil, sources))
	actual, found, err := s.ContractInputStateContext(ctx, "R", "actor")
	checkContract(t, err)
	if !found || actual != state {
		t.Fatalf("state=%+v", actual)
	}
	if _, known, err := s.ContractBoundaryReceiptContext(ctx, "R", "actor", "a.go"); err != nil || !known {
		t.Fatalf("carried receipt=%v %v", known, err)
	}
}
func TestBuildContractWitnessCaptureRejectsChangedSource(t *testing.T) {
	for _, at := range []string{"seal", "publish"} {
		t.Run(at, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			physical := contractPrimary(t, c, "R", "", "one")
			req := requestFor(c, "source-identity", "V1")
			req.Inputs.ContractWitnesses = []graph.ContractInputWitness{{GenerationID: 0, State: physical, Found: true}}
			b, err := c.Begin(ctx, req)
			checkContract(t, err)
			req.Inputs.ContractWitnesses[0].State.InputFingerprint = "caller"
			if b.attempt.record.Request.Inputs.ContractWitnesses[0].State != physical {
				t.Fatal("caller changed captured witnesses")
			}
			if _, err = c.Begin(ctx, req); err == nil {
				t.Fatal("changed sources adopted same build")
			}
			if at == "seal" {
				contractPrimary(t, c, "R", "", "two")
				if _, err = c.Seal(ctx, b); !errors.Is(err, storage.ErrCatalogStaleGuard) {
					t.Fatalf("stale seal=%v", err)
				}
				return
			}
			candidate := sealBuild(t, c, b)
			p, err := c.Prepare(ctx, candidate, changesFor(b.Version))
			checkContract(t, err)
			contractPrimary(t, c, "R", "", "two")
			before := catalogState(t, c)
			if err = p.Publish(ctx, 1); !errors.Is(err, storage.ErrCatalogStaleGuard) || catalogState(t, c) != before {
				t.Fatalf("stale publish=%v", err)
			}
		})
	}
	c := newCatalog(t)
	req := requestFor(c, "invalid-vector", "V1")
	req.Inputs.ContractWitnesses = []graph.ContractInputWitness{{GenerationID: -1}}
	if _, err := c.Begin(context.Background(), req); !errors.Is(err, graph.ErrContractInputVector) {
		t.Fatalf("invalid capture=%v", err)
	}
}
func TestContractProjectionWitnessCannotSurviveOwnerRestart(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	physical := contractPrimary(t, c, "R", "", "one")
	witness, err := c.primary.CapturePayloadInputWitness(ctx, []int64{0})
	checkContract(t, err)
	path := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(path, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	target := contractTarget(t, reopened, reopened.primary, physical, nil, "after-restart")
	target.ProjectionWitness = witness
	if _, err := reopened.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1); !errors.Is(err, storage.ErrPayloadInputChanged) {
		t.Fatalf("restarted proof=%v", err)
	}
	if !slices.Equal(target.Witnesses, []graph.ContractInputWitness{{GenerationID: 0, State: physical, Found: true}}) {
		t.Fatal("fixture changed")
	}
}
