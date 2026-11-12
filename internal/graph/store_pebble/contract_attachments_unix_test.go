//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/storage"
)

func contractPrimary(t *testing.T, c *catalog, repo, actor, fingerprint string) graph.ContractInputState {
	t.Helper()
	ctx := context.Background()
	s := c.primary
	old, found, err := s.ContractInputStateContext(ctx, repo, actor)
	checkContract(t, err)
	var expected *graph.ContractInputState
	if found {
		expected = &old
	}
	next := graph.ContractInputState{RepoPrefix: repo, CheckoutID: actor, InputVersion: "v", InputFingerprint: fingerprint}
	checkContract(t, s.BeginContractInputMutationContext(ctx, expected, next, nil))
	checkContract(t, s.AcceptContractInputMutationWithReceiptsContext(ctx, next, nil))
	next, _, err = s.ContractInputStateContext(ctx, repo, actor)
	checkContract(t, err)
	return next
}
func contractCore(t *testing.T, c *catalog, repo, actor, fingerprint string) (*store, graph.ContractInputState, graph.ContractWork) {
	t.Helper()
	ctx := context.Background()
	req := requestFor(c, "core-"+repo+"-"+fingerprint, fingerprint)
	req.Inputs.Version.Repository = repo
	b, err := c.Begin(ctx, req)
	checkContract(t, err)
	s := b.Store.(*store)
	state := graph.ContractInputState{RepoPrefix: repo, CheckoutID: actor, InputVersion: "v", InputFingerprint: fingerprint, Accepted: true}
	work := workFixture("work-" + repo + "-" + fingerprint)
	work.RepoPrefix = repo
	work.CheckoutID = actor
	work.OriginGeneration = s.ViewGeneration()
	checkContract(t, s.SetContractInputStateWithWorkContext(ctx, nil, state, []graph.ContractWork{work}))
	publishBuild(t, c, b, publicationChanges{Routes: map[string]versionRef{repo: b.Version}, Records: map[string]catalogRecord{}})
	return c.primary.AtGenerationStore(s.ViewGeneration()).(*store), state, work
}
func contractReservation(t *testing.T, c *catalog, name string, witnesses []graph.ContractInputWitness) int64 {
	t.Helper()
	req := requestFor(c, name, name)
	req.Inputs.Version.View = "attachment"
	req.Inputs.ContractWitnesses = slices.Clone(witnesses)
	b, err := c.Begin(context.Background(), req)
	checkContract(t, err)
	s := b.Store.(*store)
	checkContract(t, s.AddBatchChecked([]*graph.Node{node("R:contract", name, "R/api.go", "R", "go", graph.KindContract)}, nil))
	checkContract(t, s.SetProducerState(storage.ProducerCompleteness{Producer: "graph.contracts", State: storage.ProducerStateComplete}))
	return s.ViewGeneration()
}
func contractTarget(t *testing.T, c *catalog, s *store, physical graph.ContractInputState, work []graph.ContractWork, name string, extra ...graph.ContractInputWitness) storage.ContractAttachmentPublishTarget {
	t.Helper()
	witnesses := append([]graph.ContractInputWitness{{GenerationID: s.ViewGeneration(), State: physical, Found: true}}, extra...)
	logical, err := graph.ComposeContractInputState(physical.RepoPrefix, physical.CheckoutID, witnesses)
	checkContract(t, err)
	id := contractReservation(t, c, name, witnesses)
	tokens := make([]string, len(work))
	for i, row := range work {
		tokens[i] = row.Token
	}
	return storage.ContractAttachmentPublishTarget{Store: s, Expected: logical, Witnesses: witnesses, Attachment: graph.ContractAttachment{RepoPrefix: logical.RepoPrefix, CheckoutID: logical.CheckoutID, InputVersion: logical.InputVersion, InputFingerprint: logical.InputFingerprint, PayloadGeneration: id, CompletedTokens: tokens}, Work: work}
}
func TestContractAttachmentPublicationAndHistoricalProof(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	s, physical, work := contractCore(t, c, "R", "actor", "one")
	target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "payload-one")
	capture, err := s.CaptureContractPublicationSourceStore(ctx, target.Expected, target.Witnesses)
	checkContract(t, err)
	target.Store = capture
	result, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 11)
	checkContract(t, err)
	if len(result) != 1 || result[0] != (storage.ContractAttachmentPublication{PayloadGeneration: target.Attachment.PayloadGeneration}) {
		t.Fatalf("publication=%+v", result)
	}
	key := contractStateKey(target.Expected)
	a, proof, err := c.primary.ContractAttachmentProofContext(ctx, key)
	checkContract(t, err)
	if a == nil || a.PayloadGeneration != target.Attachment.PayloadGeneration || a.CompletedTokens != nil || !slices.Equal(proof, target.Witnesses) {
		t.Fatalf("proof=%+v %+v", a, proof)
	}
	// The exact key is catalog-wide, not scoped to the receiver's generation.
	borrowed := c.primary.AtGenerationStore(a.PayloadGeneration).(*store)
	other, err := borrowed.GetContractAttachmentContext(ctx, key)
	checkContract(t, err)
	if !slices.Equal(other.CompletedTokens, []string{work.Token}) {
		t.Fatal("missing acknowledgment tokens", other)
	}
	otherHeader := *other
	otherHeader.CompletedTokens = nil
	if !reflect.DeepEqual(a, &otherHeader) || borrowed.GetNode("R:contract").Name != "payload-one" {
		t.Fatal("attachment or payload lost its native namespace")
	}
	if s.NodeCount() != 0 {
		t.Fatal("attachment changed the core graph")
	}
	published, err := s.ContractInputIdentityPublishedContext(ctx, target.Witnesses[0])
	checkContract(t, err)
	if !published {
		t.Fatal("exact input not discoverable")
	}
	decoy := target.Witnesses[0]
	decoy.GenerationID = 0
	published, err = s.ContractInputIdentityPublishedContext(ctx, decoy)
	checkContract(t, err)
	if published {
		t.Fatal("different physical source proved publication")
	}
	rows, err := s.ContractWorkForAttachmentScopeContext(ctx, key, "R", "actor")
	checkContract(t, err)
	if len(rows) != 1 || rows[0].State != graph.ContractWorkComplete {
		t.Fatalf("serving work=%+v", rows)
	}
	raw, err := s.PendingContractWorkForScopeContext(ctx, "R", "actor")
	checkContract(t, err)
	if len(raw) != 1 || raw[0].State != graph.ContractWorkPending {
		t.Fatal("historical physical debt was rewritten")
	}
	other.CompletedTokens[0] = "caller"
	proof[0].State.InputFingerprint = "caller"
	a, proof, err = s.ContractAttachmentProofContext(ctx, key)
	checkContract(t, err)
	detached, err := s.GetContractAttachmentContext(ctx, key)
	checkContract(t, err)
	if a.CompletedTokens != nil || detached.CompletedTokens[0] != work.Token || proof[0].State.InputFingerprint != "one" {
		t.Fatal("caller mutated retained proof")
	}
	// A matching logical retry finds the winner and keeps its new reservation private.
	retry := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "unused")
	before := catalogState(t, c)
	result, err = c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{retry}, 12)
	checkContract(t, err)
	if result[0] != (storage.ContractAttachmentPublication{PayloadGeneration: a.PayloadGeneration, UnusedPayloadGeneration: retry.Attachment.PayloadGeneration}) || catalogState(t, c) != before {
		t.Fatalf("retry changed publication: %+v", result)
	}
	if c.generations[retry.Attachment.PayloadGeneration].attempt.state.Load() != building {
		t.Fatal("unused reservation sealed")
	}
	badRetry := retry
	badRetry.Work = slices.Clone(retry.Work)
	badRetry.Work[0].Scope.Causes = []string{"changed"}
	if _, err = s.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{badRetry}, 12); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("changed duplicate acknowledgment=%v", err)
	}
	badRetry = retry
	badRetry.Attachment.PayloadGeneration = 99999
	if _, err = s.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{badRetry}, 12); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatalf("unknown unused reservation=%v", err)
	}
	path := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(path, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	a2, proof2, err := reopened.primary.ContractAttachmentProofContext(ctx, key)
	checkContract(t, err)
	if !reflect.DeepEqual(a, a2) || !slices.Equal(proof, proof2) || reopened.primary.AtGenerationStore(a2.PayloadGeneration).GetNode("R:contract") == nil {
		t.Fatal("reopen lost exact historical attachment")
	}
	missing := key
	missing.InputFingerprint = "missing"
	absent, err := reopened.primary.GetContractAttachmentContext(ctx, missing)
	checkContract(t, err)
	if absent != nil {
		t.Fatal("historical lookup fell back to latest")
	}
}

func TestContractSourceAuthorityIsOneStore(t *testing.T) {
	c := newCatalog(t)
	other := newCatalog(t)
	ctx := context.Background()
	s, physical, work := contractCore(t, c, "R", "actor", "same")
	foreign, _, _ := contractCore(t, other, "R", "actor", "same")
	target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "same-owner")
	before := catalogState(t, c)
	target.Store = foreign
	if result, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1); !errors.Is(err, storage.ErrCatalogInvalidValue) || result != nil || catalogState(t, c) != before {
		t.Fatalf("foreign source=%+v %v", result, err)
	}
	// Same-owner borrowing is valid; generation-number equality across owners is not.
	target.Store = c.primary.AtGenerationStore(s.ViewGeneration())
	target.ProjectionWitness, _ = foreign.CapturePayloadInputWitness(ctx, []int64{foreign.ViewGeneration()})
	if _, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1); !errors.Is(err, storage.ErrPayloadInputChanged) {
		t.Fatalf("foreign projection proof=%v", err)
	}
	target.ProjectionWitness = nil
	capture, err := s.CaptureContractPublicationSourceStore(ctx, target.Expected, target.Witnesses)
	checkContract(t, err)
	if !s.SharesSymbolSearchCore(capture) || capture.(*store).contractSource == nil || capture.(*store).AtGenerationStore(s.ViewGeneration()).(*store).contractSource != nil {
		t.Fatal("capture authority leaked across derivation")
	}
	_, err = c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
	checkContract(t, err)
}

func TestContractAttachmentCohortRefusalsAreAtomic(t *testing.T) {
	for _, refusal := range []string{"changed-input", "captured-absence", "dependency", "work", "projection", "ack", "producer", "sibling", "duplicate-token", "duplicate-reservation", "missing-witness", "pending", "foreign-capture"} {
		t.Run(refusal, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			one, p1, w1 := contractCore(t, c, "R", "actor", "one")
			two, p2, w2 := contractCore(t, c, "S", "actor", "two")
			dep := contractPrimary(t, c, "dependency", "", "dep")
			extra := []graph.ContractInputWitness{{GenerationID: 0, State: dep, Found: true}, {GenerationID: two.ViewGeneration(), State: graph.ContractInputState{RepoPrefix: "dependency", CheckoutID: "absent"}}}
			first := contractTarget(t, c, one, p1, []graph.ContractWork{w1}, "first")
			second := contractTarget(t, c, two, p2, []graph.ContractWork{w2}, "second", extra...)
			switch refusal {
			case "changed-input":
				second.Witnesses[0].State.InputFingerprint = "changed"
			case "captured-absence":
				second.Witnesses[2].State.CheckoutID = "actor"
				second.Witnesses[2].State.RepoPrefix = "S"
			case "dependency":
				contractPrimary(t, c, "dependency", "", "new")
			case "work":
				second.Work[0].Scope.Causes = []string{"different"}
			case "projection":
				second.ProjectionWitness, _ = two.CapturePayloadInputWitness(ctx, []int64{two.ViewGeneration(), 0})
				checkContract(t, c.primary.BulkSetFileMtimes("unrelated", map[string]int64{"a.go": 1}))
			case "ack":
				second.Attachment.CompletedTokens = []string{"wrong"}
			case "producer":
				checkContract(t, c.generations[second.Attachment.PayloadGeneration].attempt.payload.SetProducerState(storage.ProducerCompleteness{Producer: "graph.contracts", State: storage.ProducerStateIncomplete}))
			case "sibling":
				second.Store = one
			case "duplicate-token":
				second.Work = append(second.Work, second.Work[0])
				second.Attachment.CompletedTokens = append(second.Attachment.CompletedTokens, w2.Token)
			case "duplicate-reservation":
				second.Attachment.PayloadGeneration = first.Attachment.PayloadGeneration
			case "missing-witness":
				second.Witnesses = nil
			case "pending":
				second.Expected.Accepted = false
			case "foreign-capture":
				captured, err := two.CaptureContractPublicationSourceStore(ctx, second.Expected, second.Witnesses)
				checkContract(t, err)
				second.Store = captured
				second.Witnesses = slices.Clone(second.Witnesses)
				second.Witnesses[2].State.CheckoutID = "another-absence"
			}
			before := catalogState(t, c)
			result, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{first, second}, 1)
			if err == nil || result != nil || catalogState(t, c) != before {
				t.Fatalf("refusal=%s result=%+v err=%v", refusal, result, err)
			}
			for _, target := range []storage.ContractAttachmentPublishTarget{first, second} {
				got, e := c.primary.GetContractAttachmentContext(ctx, contractStateKey(target.Expected))
				checkContract(t, e)
				if got != nil {
					t.Fatal("partial cohort")
				}
			}
			if c.generations[first.Attachment.PayloadGeneration].attempt.state.Load() != building {
				t.Fatal("earlier reservation sealed before later validation")
			}
		})
	}
}

func TestContractAttachmentInputAbsenceAndProjectionSelection(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	s, physical, work := contractCore(t, c, "R", "actor", "one")
	target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "payload", graph.ContractInputWitness{GenerationID: s.ViewGeneration(), State: graph.ContractInputState{RepoPrefix: "S", CheckoutID: "missing"}})
	for _, ids := range [][]int64{{s.ViewGeneration(), 0}, {0}, {s.ViewGeneration(), s.ViewGeneration()}} {
		proof, err := s.CapturePayloadInputWitness(ctx, ids)
		checkContract(t, err)
		target.ProjectionWitness = proof
		if slices.Contains(ids, int64(0)) {
			if _, err = c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1); !errors.Is(err, storage.ErrPayloadInputChanged) {
				t.Fatalf("non-exact clock vector accepted: %v", err)
			}
		}
	}
	// Duplicate generation IDs capture once, and unrelated primary writes do not
	// invalidate a clock that explicitly excludes primary.
	checkContract(t, c.primary.BulkSetFileMtimes("unrelated", map[string]int64{"a.go": 1}))
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
	checkContract(t, err)
	if _, err = s.CaptureContractPublicationSourceStore(ctx, target.Expected, append(target.Witnesses, target.Witnesses[0])); !errors.Is(err, graph.ErrContractInputVector) && !errors.Is(err, graph.ErrContractProjectionStale) {
		t.Fatalf("duplicate witnesses=%v", err)
	}
}

func TestContractAttachmentPublicationFaultsRecoverWholeCohort(t *testing.T) {
	for _, point := range baseFaultPoints[7:] {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			s, p, w := contractCore(t, c, "R", "actor", "one")
			other, p2, w2 := contractCore(t, c, "S", "actor", "two")
			target := contractTarget(t, c, s, p, []graph.ContractWork{w}, "payload")
			second := contractTarget(t, c, other, p2, []graph.ContractWork{w2}, "payload-two")
			targets := []storage.ContractAttachmentPublishTarget{target, second}
			stop := errors.New("stop attachment publication")
			c.opts.faultHook = func(name string) error {
				if name == point {
					return stop
				}
				return nil
			}
			result, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, targets, 1)
			if !errors.Is(err, stop) || result != nil {
				t.Fatalf("fault=%+v %v", result, err)
			}
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				_, err = c.primary.GetContractAttachmentContext(ctx, contractStateKey(target.Expected))
				wantKind(t, err, indeterminate)
			}
			c.opts.faultHook = nil
			checkContract(t, c.Recover(ctx))
			committed := point == "pointer_replace" || point == "pointer_parent_sync"
			for _, target := range targets {
				got, err := c.primary.GetContractAttachmentContext(ctx, contractStateKey(target.Expected))
				checkContract(t, err)
				if (got != nil) != committed {
					t.Fatalf("recovered partial cohort: attachment=%+v", got)
				}
			}
		})
	}
}

func TestContractAttachmentBoundaryRefusals(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	s, p, w := contractCore(t, c, "R", "actor", "one")
	target := contractTarget(t, c, s, p, []graph.ContractWork{w}, "payload")
	cancel, cancelFn := context.WithCancel(ctx)
	cancelFn()
	for _, bad := range []context.Context{nil, cancel} {
		if _, err := s.PublishContractAttachmentsWithInputsContext(bad, []storage.ContractAttachmentPublishTarget{target}, 1); err == nil {
			t.Fatal("invalid context accepted")
		}
		if _, err := s.GetContractAttachmentContext(bad, contractStateKey(target.Expected)); err == nil {
			t.Fatal("invalid read context accepted")
		}
	}
	if _, err := s.GetContractAttachmentContext(ctx, graph.ContractAttachmentKey{}); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("empty key=%v", err)
	}
	if _, err := s.PublishContractAttachmentsWithInputsContext(ctx, nil, -1); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("negative timestamp=%v", err)
	}
	before := catalogState(t, c)
	empty, err := s.PublishContractAttachmentsWithInputsContext(ctx, nil, 0)
	checkContract(t, err)
	if empty == nil || len(empty) != 0 || catalogState(t, c) != before {
		t.Fatal("empty cohort mutated catalog")
	}
	if _, err := s.CapturePayloadInputWitness(ctx, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("empty proof=%v", err)
	}
	if _, err := s.CapturePayloadInputWitness(ctx, []int64{-1}); err == nil {
		t.Fatal("negative generation captured")
	}
	if _, err := s.ContractWorkForAttachmentScopeContext(ctx, contractStateKey(target.Expected), "S", "actor"); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("foreign work repo=%v", err)
	}
	if _, err := s.ContractInputIdentityPublishedContext(ctx, graph.ContractInputWitness{}); !errors.Is(err, graph.ErrContractInputVector) {
		t.Fatalf("absent published input=%v", err)
	}
}

func TestPublishedContractInputHistoryAdvancesOnlyPublishedPredecessor(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	physical := contractPrimary(t, c, "R", "", "one")
	target := contractTarget(t, c, c.primary, physical, nil, "payload")
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
	checkContract(t, err)
	two := contractPrimary(t, c, "R", "", "two")
	three := contractPrimary(t, c, "R", "", "three")
	for _, state := range []graph.ContractInputState{two, three} {
		if state.PreviousInputVersion != "v" || state.PreviousInputFingerprint != "one" {
			t.Fatalf("previous=%+v", state)
		}
	}
	// Publishing a composed cohort also advances its effective physical source.
	dep := contractPrimary(t, c, "S", "", "dep")
	target = contractTarget(t, c, c.primary, three, nil, "payload-three", graph.ContractInputWitness{GenerationID: 0, State: dep, Found: true})
	_, err = c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 2)
	checkContract(t, err)
	four := contractPrimary(t, c, "R", "", "four")
	if four.PreviousInputFingerprint != "three" {
		t.Fatalf("composed predecessor=%+v", four)
	}
}

func TestContractAttachmentManifestRefusesBrokenProofIndexes(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	s, p, w := contractCore(t, c, "R", "actor", "one")
	target := contractTarget(t, c, s, p, []graph.ContractWork{w}, "payload")
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
	checkContract(t, err)
	for _, field := range []string{"source-index", "logical-index", "payload", "witness", "ack"} {
		t.Run(field, func(t *testing.T) {
			raw, err := json.Marshal(c.manifest)
			checkContract(t, err)
			var m catalogManifest
			checkContract(t, json.Unmarshal(raw, &m))
			key := contractAttachmentKey(contractStateKey(target.Expected))
			r := m.Attachments[key]
			switch field {
			case "source-index":
				m.PublishedSources = map[string]bool{}
			case "logical-index":
				m.PublishedInputs = map[string]bool{}
			case "payload":
				delete(m.SealedGenerations, r.Attachment.PayloadGeneration)
			case "witness":
				r.Witnesses[0].State.InputFingerprint = "wrong"
				m.Attachments[key] = r
			case "ack":
				r.Attachment.CompletedTokens = []string{"wrong"}
				m.Attachments[key] = r
			}
			if err := validateManifest(m); err == nil {
				t.Fatal("malformed attachment manifest accepted")
			}
		})
	}
	var seal baseSeal
	ref := c.manifest.SealedGenerations[target.Attachment.PayloadGeneration]
	_, err = readJSON(filepath.Join(c.root, "objects", ref.Seal, "seal.json"), &seal)
	checkContract(t, err)
	if !slices.Equal(seal.Attempt.Request.Inputs.ContractWitnesses, target.Witnesses) || catalogFormat != 6 {
		t.Fatal("seal omitted physical identity or format bump")
	}
}

var _ graphview.MaterializerStore = (*store)(nil)

// contractReadinessHandle mirrors internal/graphview/contract_storage_capabilities.go.
var _ interface {
	ContractWorkContext(context.Context) ([]graph.ContractWork, error)
	ContractWorkForScopeContext(context.Context, string, string) ([]graph.ContractWork, error)
	GetContractStateContext(context.Context, string) (graph.ContractState, bool, error)
	ProducerStates() ([]storage.ProducerCompleteness, error)
} = (*store)(nil)

func TestContractSourceCaptureRejectsSiblingAndMissingBaseline(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	one, physical, _ := contractCore(t, c, "R", "actor", "one")
	two, other, _ := contractCore(t, c, "R", "actor", "two")
	witnesses := []graph.ContractInputWitness{{GenerationID: two.ViewGeneration(), State: other, Found: true}}
	logical, err := graph.ComposeContractInputState("R", "actor", witnesses)
	checkContract(t, err)
	if _, err = one.CaptureContractPublicationSourceStore(ctx, logical, witnesses); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("sibling capture=%v", err)
	}
	primary := contractPrimary(t, c, "R", "actor", "primary")
	witnesses = []graph.ContractInputWitness{{GenerationID: 0, State: primary, Found: true}}
	logical, err = graph.ComposeContractInputState("R", "actor", witnesses)
	checkContract(t, err)
	if _, err = one.CaptureContractPublicationSourceStore(ctx, logical, witnesses); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("missing selected baseline=%v", err)
	}
	witnesses = []graph.ContractInputWitness{{GenerationID: one.ViewGeneration(), State: physical, Found: true}}
	logical, err = graph.ComposeContractInputState("R", "actor", witnesses)
	checkContract(t, err)
	if _, err = one.CaptureContractPublicationSourceStore(ctx, logical, witnesses); err != nil {
		t.Fatalf("retained selected core=%v", err)
	}
}

func TestContractAttachmentCohortPublishesEveryTargetOnce(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	one, p1, w1 := contractCore(t, c, "R", "actor", "one")
	two, p2, w2 := contractCore(t, c, "S", "actor", "two")
	targets := []storage.ContractAttachmentPublishTarget{
		contractTarget(t, c, one, p1, []graph.ContractWork{w1}, "payload-one"),
		contractTarget(t, c, two, p2, []graph.ContractWork{w2}, "payload-two"),
	}
	epoch := c.manifest.Epoch
	results, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, targets, 1)
	checkContract(t, err)
	if len(results) != 2 || c.manifest.Epoch != epoch+1 {
		t.Fatalf("cohort=%+v epoch=%d", results, c.manifest.Epoch)
	}
	for i, target := range targets {
		got, err := c.primary.GetContractAttachmentContext(ctx, contractStateKey(target.Expected))
		checkContract(t, err)
		if got == nil || got.PayloadGeneration != target.Attachment.PayloadGeneration || results[i].PayloadGeneration != got.PayloadGeneration {
			t.Fatalf("target %d missing: %+v %+v", i, got, results)
		}
	}
}

func TestContractAttachmentRechecksInputsAfterSealing(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	physical := contractPrimary(t, c, "R", "", "one")
	target := contractTarget(t, c, c.primary, physical, nil, "late-input")
	done := make(chan error, 1)
	c.opts.faultHook = func(point string) error {
		if point != "payload_write" {
			return nil
		}
		go func() {
			next := physical
			next.InputFingerprint = "two"
			next.Accepted = false
			err := c.primary.BeginContractInputMutationContext(ctx, &physical, next, nil)
			if err == nil {
				err = c.primary.AcceptContractInputMutationWithReceiptsContext(ctx, next, nil)
			}
			done <- err
		}()
		select {
		case err := <-done:
			done <- err
			return err
		case <-time.After(2 * time.Second):
			return errors.New("writer gate held during bulk seal")
		}
	}
	before := catalogState(t, c)
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
	c.opts.faultHook = nil
	select {
	case writeErr := <-done:
		checkContract(t, writeErr)
	case <-time.After(2 * time.Second):
		t.Fatal("late writer did not stop")
	}
	if !errors.Is(err, storage.ErrCatalogStaleGuard) || catalogState(t, c) != before {
		t.Fatalf("late input published: %v", err)
	}
}
