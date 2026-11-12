//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func censusRoot(t *testing.T, c *catalog) (storage.DedicatedBaseBuildClaim, *store) {
	t.Helper()
	d := nativeDesire(t, c)
	claim, err := c.ClaimDedicatedBaseBuild(context.Background(), storage.ClaimDedicatedBaseBuildRequest{Desire: d, AttemptToken: "census", CreatedAt: 20})
	checkContract(t, err)
	h, err := c.primary.AtManagedGenerationStore(claim.GenerationID)
	checkContract(t, err)
	return claim, h.(*store)
}

func seedCensus(t *testing.T, s *store, actor string) (graph.ContractInputState, graph.ContractBoundaryReceipt, graph.ContractWork) {
	t.Helper()
	ctx := context.Background()
	old := graph.ContractInputState{RepoPrefix: "R", CheckoutID: actor, InputVersion: "input-v1", InputFingerprint: "old", Accepted: true}
	debt := workFixture("old-debt")
	debt.CheckoutID, debt.OriginGeneration = actor, s.ViewGeneration()
	checkContract(t, s.SetContractInputStateWithWorkContext(ctx, nil, old, []graph.ContractWork{debt}))
	row := receiptFixture("nested/字.go", "old")
	row.CheckoutID, row.Accepted = actor, true
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	checkContract(t, s.SetContractBoundaryReceiptBaselineContext(ctx, graph.ContractBoundaryReceiptBaseline{RepoPrefix: old.RepoPrefix, CheckoutID: actor, Version: row.Version, Fingerprint: "old-census"}))
	return old, row, debt
}

func TestContractCensusResetRetainsDebtAndOtherNamespaces(t *testing.T) {
	ctx := context.Background()
	c := newCatalog(t)
	claim, s := censusRoot(t, c)
	old, row, debt := seedCensus(t, s, claim.Desire.Authority.Owner.CheckoutID)
	other := row
	other.CheckoutID = "other/字"
	foreign := row
	foreign.RepoPrefix = "R/nested"
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{other, foreign}))
	pending := debt
	pending.Token, pending.InputFingerprint = "new-full-census", "new"
	next := old
	next.InputFingerprint = pending.InputFingerprint
	pointer := c.pointer
	checkContract(t, s.RestartContractFullRootCensusContext(ctx, old, next, []graph.ContractWork{pending}))
	if !reflect.DeepEqual(c.pointer, pointer) {
		t.Fatal("payload reset changed catalog")
	}
	checkCensusReset(t, s, next, row, []graph.ContractWork{debt, pending}, other, foreign)
	// A stale replay cannot clear new evidence or insert an earlier work prefix.
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	before := sidecarsForTest(t, s)
	staleWork := pending
	staleWork.Token = "must-not-land"
	if err := s.RestartContractFullRootCensusContext(ctx, old, next, []graph.ContractWork{staleWork}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, sidecarsForTest(t, s)) || s.Err() != nil {
		t.Fatal("stale reset changed or poisoned payload")
	}
	next2 := next
	next2.InputFingerprint = "newer"
	checkContract(t, s.RestartContractFullRootCensusContext(ctx, next, next2, nil))
	checkContract(t, c.primary.PublishPayloadGeneration(ctx, claim.GenerationID, 30))
	checkCensusReset(t, c.primary.AtGenerationStore(claim.GenerationID).(*store), next2, row, []graph.ContractWork{debt, pending}, other, foreign)
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	checkCensusReset(t, reopened.primary.AtGenerationStore(claim.GenerationID).(*store), next2, row, []graph.ContractWork{debt, pending}, other, foreign)
}

func checkCensusReset(t *testing.T, s *store, next graph.ContractInputState, row graph.ContractBoundaryReceipt, work []graph.ContractWork, others ...graph.ContractBoundaryReceipt) {
	t.Helper()
	ctx := context.Background()
	actual, found, err := s.ContractInputStateContext(ctx, next.RepoPrefix, next.CheckoutID)
	if err != nil || !found || actual != next {
		t.Fatalf("state=%+v found=%v err=%v", actual, found, err)
	}
	baseline, err := s.ContractBoundaryReceiptBaselineContext(ctx, next.RepoPrefix, next.CheckoutID)
	if err != nil || baseline != nil {
		t.Fatalf("baseline=%+v err=%v", baseline, err)
	}
	removed, known, err := s.ContractBoundaryReceiptContext(ctx, next.RepoPrefix, next.CheckoutID, row.FilePath)
	if err != nil || known || removed != nil {
		t.Fatalf("reset receipt=%+v known=%v err=%v", removed, known, err)
	}
	removed, known, err = s.ContractBoundaryReceiptContext(ctx, next.RepoPrefix, next.CheckoutID, "never-seen.go")
	if err != nil || known || removed != nil {
		t.Fatal("reset retained absence evidence", err)
	}
	stamps, err := s.ContractBoundaryReceiptStampsContext(ctx, next.RepoPrefix, next.CheckoutID, nil)
	if err != nil || len(stamps) != 0 {
		t.Fatal(stamps, err)
	}
	for _, read := range []func(context.Context, []string, int) ([]graph.ContractBoundaryReceipt, error){s.ContractBoundaryReceiptsForLookupKeysContext, s.ContractBoundaryReceiptsForProducedKeysContext} {
		rows, err := read(ctx, append(row.LookupKeys, row.ProducedKeys...), 10)
		if err != nil || len(rows) != len(others) {
			t.Fatal(rows, err)
		}
		for _, other := range others {
			got, known, err := s.ContractBoundaryReceiptContext(ctx, other.RepoPrefix, other.CheckoutID, other.FilePath)
			if err != nil || !known || !reflect.DeepEqual(got, &other) {
				t.Fatal(got, known, err)
			}
		}
	}
	work = slices.Clone(work)
	slices.SortFunc(work, func(a, b graph.ContractWork) int { return strings.Compare(a.Token, b.Token) })
	got, err := s.ContractWorkContext(ctx)
	if err != nil || !reflect.DeepEqual(got, work) {
		t.Fatal(got, err)
	}
}

func TestContractCensusResetRefusalsPreserveEvidence(t *testing.T) {
	for _, mode := range []string{"stale_input", "wrong_actor", "wrong_repo", "unaccepted_expected", "unaccepted_next", "different_version", "empty_actor", "invalid_expected", "invalid_expected_fingerprint", "invalid_next", "invalid_work", "duplicate_work", "completed_work", "foreign_work", "work_limit", "nil_context", "canceled", "deadline", "failed_claim", "replaced_claim", "uncertain", "rotated_authority", "changed_desire", "sealed", "published", "layer", "lower", "plain_full_base", "request_label", "primary", "token_collision"} {
		t.Run(mode, func(t *testing.T) {
			c := newCatalog(t)
			claim, s := censusRoot(t, c)
			ctx := context.Background()
			old, _, debt := seedCensus(t, s, claim.Desire.Authority.Owner.CheckoutID)
			expected, next := old, old
			next.InputFingerprint = "new"
			pending := debt
			pending.Token, pending.InputFingerprint = "new-debt", "new"
			work := []graph.ContractWork{pending}
			switch mode {
			case "stale_input":
				expected.InputFingerprint = "stale"
			case "wrong_actor":
				expected.CheckoutID, next.CheckoutID = "other", "other"
				checkContract(t, s.SetContractInputStateWithWorkContext(ctx, nil, expected, nil))
				work = nil
			case "wrong_repo":
				expected.RepoPrefix, next.RepoPrefix = "S", "S"
				checkContract(t, s.SetContractInputStateWithWorkContext(ctx, nil, expected, nil))
				work = nil
			case "unaccepted_expected":
				expected.Accepted = false
			case "unaccepted_next":
				next.Accepted = false
			case "different_version":
				next.InputVersion = "input-v2"
			case "empty_actor":
				expected.CheckoutID, next.CheckoutID = "", ""
			case "invalid_expected":
				expected.InputVersion, next.InputVersion = "", ""
			case "invalid_expected_fingerprint":
				expected.InputFingerprint = ""
			case "invalid_next":
				next.InputFingerprint = ""
			case "invalid_work":
				work[0].Token = ""
			case "duplicate_work":
				work = append(work, pending)
			case "completed_work":
				work[0].State = graph.ContractWorkComplete
			case "foreign_work":
				work[0].RepoPrefix = "S"
			case "work_limit":
				work = make([]graph.ContractWork, contractWorkLimit+1)
			case "nil_context":
				ctx = nil //nolint:staticcheck // Intentional invalid-context rejection.
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "deadline":
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Time{})
				cancel()
			case "uncertain":
				c.uncertain = true
			case "replaced_claim":
				checkContract(t, c.FailDedicatedBaseBuild(ctx, storage.FailDedicatedBaseBuildRequest{Claim: claim, Error: "replace"}))
				_, err := c.ClaimDedicatedBaseBuild(ctx, storage.ClaimDedicatedBaseBuildRequest{Desire: claim.Desire, AttemptToken: "replacement"})
				checkContract(t, err)
			case "failed_claim":
				checkContract(t, c.FailDedicatedBaseBuild(ctx, storage.FailDedicatedBaseBuildRequest{Claim: claim, Error: "failed"}))
			case "rotated_authority":
				_, err := c.AcquireDedicatedBaseAuthority(ctx, storage.AcquireDedicatedBaseAuthorityRequest{GraphID: claim.Desire.Authority.GraphID, Owner: claim.Desire.Authority.Owner, ExpectedEpoch: claim.Desire.Authority.Epoch, ExpectedToken: claim.Desire.Authority.Token, Token: "rotated"})
				checkContract(t, err)
			case "changed_desire":
				identity := claim.Desire.Identity
				identity.TreeOID = "new-tree"
				_, err := c.RecordDedicatedBaseDesire(ctx, storage.RecordDedicatedBaseDesireRequest{Authority: claim.Desire.Authority, ExpectedDesiredEpoch: claim.Desire.Epoch, Identity: identity})
				checkContract(t, err)
			case "sealed":
				_, err := c.Seal(ctx, &baseBuild{Operation: c.generations[claim.GenerationID].record.Request.Operation, Store: c.generations[claim.GenerationID].attempt.payload, attempt: c.generations[claim.GenerationID].attempt})
				checkContract(t, err)
			case "published":
				checkContract(t, c.primary.PublishPayloadGeneration(ctx, claim.GenerationID, 30))
			case "layer", "lower":
				// Use a real non-root dedicated request, not a forged ownership flag.
				checkContract(t, c.FailDedicatedBaseBuild(ctx, storage.FailDedicatedBaseBuildRequest{Claim: claim, Error: "replace"}))
				r := storage.ClaimDedicatedBaseBuildRequest{Desire: claim.Desire, AttemptToken: "nonroot"}
				if mode == "layer" {
					r.LayerID = "layer"
				} else {
					r.LowerViewFingerprint = "lower"
				}
				other, err := c.ClaimDedicatedBaseBuild(ctx, r)
				checkContract(t, err)
				h, err := c.primary.AtManagedGenerationStore(other.GenerationID)
				checkContract(t, err)
				s = h.(*store)
				old, _, _ = seedCensus(t, s, old.CheckoutID)
				expected, next = old, old
				next.InputFingerprint = "new"
				work = nil
			case "plain_full_base":
				b, err := c.Begin(ctx, requestFor(c, "plain", "plain"))
				checkContract(t, err)
				s = b.attempt.payload
				_, _, _ = seedCensus(t, s, old.CheckoutID)
			case "request_label":
				r := storage.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: claim.Desire.Authority.GraphID, CheckoutID: old.CheckoutID, GenerationKind: "dedicated", TreeOID: claim.Desire.Identity.TreeOID}
				_, h, err := c.primary.BeginPayloadGenerationStore(ctx, r)
				checkContract(t, err)
				s = h.(*store)
				_, _, _ = seedCensus(t, s, old.CheckoutID)
			case "primary":
				s = c.primary
			case "token_collision":
				collision := debt
				collision.InputFingerprint = "changed-token"
				work = append(work, collision)
			}
			before, pointer := sidecarsForTest(t, s), c.pointer
			transactions := c.identity.transactions.Load()
			err := s.RestartContractFullRootCensusContext(ctx, expected, next, work)
			if err == nil {
				t.Fatal("reset accepted", mode)
			}
			if mode == "invalid_expected_fingerprint" && !errors.Is(err, storage.ErrCatalogInvalidValue) {
				t.Fatal(err)
			}
			if (mode == "canceled" || mode == "deadline") && c.identity.transactions.Load() != transactions {
				t.Fatal("canceled request entered native writer")
			}
			if mode == "stale_input" && !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, sidecarsForTest(t, s)) || !reflect.DeepEqual(c.pointer, pointer) || s.Err() != nil {
				t.Fatal("rejection changed or poisoned payload/catalog", err)
			}
		})
	}
}

func TestContractCensusRequiresCurrentNativeRootIdentity(t *testing.T) {
	for _, mode := range []string{"generation_state", "generation_owner", "generation_kind", "parent", "generation_missing", "claim_generation", "publication_missing", "physical_identity", "owner_unavailable", "receipt_corrupt"} {
		t.Run(mode, func(t *testing.T) {
			c := newCatalog(t)
			claim, s := censusRoot(t, c)
			ctx := context.Background()
			old, _, _ := seedCensus(t, s, claim.Desire.Authority.Owner.CheckoutID)
			next := old
			next.InputFingerprint = "new"
			key := nativeGenerationKey(claim.GenerationID)
			g, _, err := nativeCatalogRead[storage.ViewGeneration](c.manifest, key)
			checkContract(t, err)
			switch mode {
			case "generation_state":
				g.State = storage.ViewGenerationFailed
			case "generation_owner":
				g.OwnerKind = "ref_view"
			case "generation_kind":
				g.GenerationKind = "overlay"
			case "parent":
				g.BaseGenerationID = 999
			case "generation_missing":
				delete(c.manifest.Records, key)
			case "claim_generation", "publication_missing":
				pk := nativeCatalogKey("publication", g.GraphID)
				pub, _, err := nativeCatalogRead[storage.DedicatedBasePublication](c.manifest, pk)
				checkContract(t, err)
				if mode == "publication_missing" {
					delete(c.manifest.Records, pk)
				} else {
					pub.Claim.GenerationID++
					checkContract(t, nativeCatalogPut(&c.manifest, pk, pub))
				}
			case "physical_identity":
				c.generations[g.GenerationID].record.Request.Inputs.PayloadRequest.TreeOID = "foreign-tree"
			case "owner_unavailable":
				ck := nativeCatalogKey("checkout", old.CheckoutID)
				owner, _, err := nativeCatalogRead[storage.Checkout](c.manifest, ck)
				checkContract(t, err)
				owner.State = storage.CheckoutStateUnavailable
				checkContract(t, nativeCatalogPut(&c.manifest, ck, owner))
			case "receipt_corrupt":
				checkContract(t, s.write(func(w *baseWrite) error {
					bad := receiptFixture("bad.go", "bad")
					bad.CheckoutID = "mismatch"
					return putSidecar(w, sidecarKey(contractReceiptNS, old.RepoPrefix, old.CheckoutID, "bad.go"), bad)
				}))
			}
			if mode == "generation_state" || mode == "generation_owner" || mode == "generation_kind" || mode == "parent" {
				checkContract(t, nativeCatalogPut(&c.manifest, key, g))
			}
			before, pointer := sidecarsForTest(t, s), catalogState(t, c)
			if err := s.RestartContractFullRootCensusContext(ctx, old, next, nil); err == nil {
				t.Fatal("accepted", mode)
			}
			if !reflect.DeepEqual(before, sidecarsForTest(t, s)) || catalogState(t, c) != pointer {
				t.Fatal("rejection changed data")
			}
			if mode == "receipt_corrupt" {
				if s.Err() == nil {
					t.Fatal("stored corruption was not retained")
				}
				// This fixture deliberately corrupts a private build; close reports it.
				if err := c.Close(); err == nil {
					t.Fatal("close hid corruption")
				}
			}
		})
	}
}

func TestContractCensusRejectsAbsentAndClosedOwner(t *testing.T) {
	ctx := context.Background()
	old := graph.ContractInputState{RepoPrefix: "R", CheckoutID: "owner", InputVersion: "v1", InputFingerprint: "old", Accepted: true}
	if err := (*store)(nil).RestartContractFullRootCensusContext(ctx, old, old, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	standalone := newBase(t)
	if err := standalone.RestartContractFullRootCensusContext(ctx, old, old, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	c := newCatalog(t)
	claim, s := censusRoot(t, c)
	old, _, _ = seedCensus(t, s, claim.Desire.Authority.Owner.CheckoutID)
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	before := catalogState(t, reopened)
	if err := s.RestartContractFullRootCensusContext(ctx, old, old, nil); err == nil {
		t.Fatal("prior owner reset")
	}
	if catalogState(t, reopened) != before {
		t.Fatal("prior owner changed new owner")
	}
}

var _ interface {
	PendingContractWorkForScopeContext(ctx context.Context, repo, checkout string) ([]graph.ContractWork, error)
	AcceptContractBoundaryReceiptsContext(ctx context.Context, expected []graph.ContractBoundaryReceipt) error
	AcceptContractInputMutationWithReceiptsContext(ctx context.Context, expected graph.ContractInputState, receipts []graph.ContractBoundaryReceipt) error
	BeginContractInputMutationContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork) error
	BeginContractInputMutationWithReceiptsContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, receipts []graph.ContractBoundaryReceipt) error
	ContractBoundaryReceiptForVersionContext(ctx context.Context, repo, actor, file, version string) (*graph.ContractBoundaryReceipt, bool, error)
	ContractBoundaryReceiptsForLookupKeysContext(ctx context.Context, keys []string, limit int) ([]graph.ContractBoundaryReceipt, error)
	ContractBoundaryReceiptsForPathsContext(ctx context.Context, repo, actor string, paths []string) (map[string]*graph.ContractBoundaryReceipt, error)
	ContractCoreWindowGaps(repo string, paths []string, since time.Time) []storage.ContractCoreWindowGap
	ContractInputStateContext(ctx context.Context, repo, checkout string) (graph.ContractInputState, bool, error)
	ContractReceiptWriteSeqs(repo, checkout string, paths []string) map[string]uint64
	EndContractCoreWrites(repo, checkout string, seqs map[string]uint64)
	OrphanContractCoreWrites(repo, checkout string, seqs map[string]uint64)
	RestartContractFullRootCensusContext(ctx context.Context, expected, next graph.ContractInputState, work []graph.ContractWork) error
	SetContractBoundaryReceiptBaselineContext(ctx context.Context, row graph.ContractBoundaryReceiptBaseline) error
	SetContractBoundaryReceiptsContext(ctx context.Context, rows []graph.ContractBoundaryReceipt) error
	SetContractBoundaryReceiptsWithSourcesContext(ctx context.Context, rows []graph.ContractBoundaryReceipt, sources []graph.ContractBoundaryReceiptSource) error
	SetContractInputStateWithWorkContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork) error
	SetContractInputStateWithWorkReceiptsAndSourcesContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, receipts []graph.ContractBoundaryReceipt, sources []graph.ContractBoundaryReceiptSource) error
	SettleContractReceiptWrites(repo, checkout string, seqs map[string]uint64)
	ViewGeneration() int64
} = (*store)(nil)
