//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func fillContractLedger(t *testing.T, s *store, fingerprint string) graph.ContractInputState {
	t.Helper()
	ctx := context.Background()
	state := graph.ContractInputState{RepoPrefix: "R", CheckoutID: "actor", InputVersion: "input-v1", InputFingerprint: fingerprint, Accepted: true}
	work := workFixture("debt-" + fingerprint)
	work.CheckoutID = "actor"
	row := receiptFixture("nested/a.go", fingerprint)
	row.CheckoutID = "actor"
	row.Accepted = true
	checkContract(t, s.SetContractInputStateWithWorkAndReceiptsContext(ctx, nil, state, []graph.ContractWork{work}, []graph.ContractBoundaryReceipt{row}))
	checkContract(t, s.SetContractBoundaryReceiptBaselineContext(ctx, graph.ContractBoundaryReceiptBaseline{RepoPrefix: "R", CheckoutID: "actor", Version: "boundary-v1", Fingerprint: "complete-" + fingerprint}))
	checkContract(t, s.SetContractState(graph.ContractState{RepoPrefix: "R", IndexedSHA: fingerprint, CompletedAt: 123, ContractCount: 0}))
	return state
}
func TestContractLedgersSurviveSealPublicationAndReopen(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	req := requestFor(c, "contract-one", "V1")
	state := graph.ContractInputState{RepoPrefix: "R", CheckoutID: "actor", InputVersion: "input-v1", InputFingerprint: "one", Accepted: true}
	req.Inputs.ContractInputs = []graph.ContractInputState{state}
	b := startBuild(t, c, req, "One")
	s := b.Store.(*store)
	fillContractLedger(t, s, "one")
	if err := s.BeginContractInputMutationContext(ctx, nil, state, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("full base began a primary mutation: %v", err)
	}
	before := sidecarsForTest(t, s)
	sealed := publishBuild(t, c, b, changesFor(b.Version))
	old := mustPin(t, c)
	mapped := old.Reader.(*store)
	if !reflect.DeepEqual(before, sidecarsForTest(t, mapped)) {
		t.Fatal("dense copy lost a contract ledger")
	}
	var seal baseSeal
	_, err := readJSON(filepath.Join(c.root, "objects", sealed.reference.Seal, "seal.json"), &seal)
	checkContract(t, err)
	want := []namespaceInventory{{"contract_inputs", 1}, {"contract_keys_by_owner", 2}, {"contract_receipt_baselines", 1}, {"contract_receipt_stamps", 1}, {"contract_receipts", 1}, {"contract_receipts_by_key", 2}, {"contract_state", 1}, {"contract_work", 1}, {"contract_work_by_scope", 1}}
	if !slices.Equal(seal.Namespaces, want) {
		t.Fatalf("contract namespace inventory=%+v want=%+v", seal.Namespaces, want)
	}
	b2 := startBuild(t, c, requestFor(c, "contract-two", "V2"), "Two")
	fillContractLedger(t, b2.Store.(*store), "two")
	publishBuild(t, c, b2, changesFor(b2.Version))
	current := mustPin(t, c)
	newState, found, err := current.Reader.(*store).ContractInputStateContext(ctx, "R", "actor")
	if err != nil || !found || newState.InputFingerprint != "two" {
		t.Fatalf("new state=%+v %v %v", newState, found, err)
	}
	oldState, found, err := mapped.ContractInputStateContext(ctx, "R", "actor")
	if err != nil || !found || oldState != state {
		t.Fatalf("old pin mixed state=%+v %v %v", oldState, found, err)
	}
	marker, found, err := mapped.GetContractStateContext(ctx, "R")
	if err != nil || !found || marker.ContractCount != 0 || marker.IndexedSHA != "one" {
		t.Fatalf("completed zero-output state=%+v %v %v", marker, found, err)
	}
	row, known, err := mapped.ContractBoundaryReceiptForVersionContext(ctx, "R", "actor", "absent.go", "boundary-v1")
	if err != nil || !known || row != nil {
		t.Fatalf("sealed baseline=%+v %v %v", row, known, err)
	}
	for _, err := range []error{mapped.SetContractWork(ctx, nil), mapped.SetContractBoundaryReceiptsContext(ctx, nil), mapped.SetContractBoundaryReceiptBaselineContext(ctx, graph.ContractBoundaryReceiptBaseline{RepoPrefix: "R", Version: "v", Fingerprint: "f"}), mapped.SetContractInputStateWithWorkContext(ctx, &state, state, nil), mapped.SetContractState(marker)} {
		if !errors.Is(err, storage.ErrPayloadGenerationSealed) {
			t.Fatalf("sealed ledger write=%v", err)
		}
	}
	checkContract(t, old.Release())
	checkContract(t, current.Release())
	path := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(path, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	pin, err := reopened.Open(ctx, "checkout-A")
	checkContract(t, err)
	defer func() { checkContract(t, pin.Release()) }()
	state2, found, err := pin.Reader.(*store).ContractInputStateContext(ctx, "R", "actor")
	if err != nil || !found || state2.InputFingerprint != "two" {
		t.Fatalf("reopened state=%+v %v %v", state2, found, err)
	}
}
func TestBuildCapturesContractInputIdentity(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	req := requestFor(c, "captured-contract", "V1")
	state := graph.ContractInputState{RepoPrefix: "R", InputVersion: "v", InputFingerprint: "f", Accepted: true}
	req.Inputs.ContractInputs = []graph.ContractInputState{state}
	b, err := c.Begin(ctx, req)
	checkContract(t, err)
	req.Inputs.ContractInputs[0].InputFingerprint = "caller-mutated"
	if b.attempt.record.Request.Inputs.ContractInputs[0] != state {
		t.Fatal("caller changed captured contract identity")
	}
	if _, err = c.Begin(ctx, req); err == nil {
		t.Fatal("changed contract input adopted the same operation")
	}
	for _, field := range []string{"version", "fingerprint", "pending", "duplicate"} {
		req = requestFor(c, "invalid-"+field, "V1")
		req.Inputs.ContractInputs = []graph.ContractInputState{state}
		switch field {
		case "version":
			req.Inputs.ContractInputs[0].InputVersion = ""
		case "fingerprint":
			req.Inputs.ContractInputs[0].InputFingerprint = ""
		case "pending":
			req.Inputs.ContractInputs[0].Accepted = false
		case "duplicate":
			req.Inputs.ContractInputs = append(req.Inputs.ContractInputs, state)
		}
		if _, err = c.Begin(ctx, req); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatalf("invalid identity %s=%v", field, err)
		}
	}
}
func TestSealRefusesPendingOrChangedContractInputs(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "changed", true: "pending"}[pending], func(t *testing.T) {
			c := newCatalog(t)
			old := startBuild(t, c, requestFor(c, "old", "V0"), "Old")
			publishBuild(t, c, old, changesFor(old.Version))
			before := catalogState(t, c)
			req := requestFor(c, "new", "V1")
			expected := graph.ContractInputState{RepoPrefix: "R", CheckoutID: "actor", InputVersion: "input-v1", InputFingerprint: "expected", Accepted: true}
			req.Inputs.ContractInputs = []graph.ContractInputState{expected}
			b := startBuild(t, c, req, "New")
			s := b.Store.(*store)
			fillContractLedger(t, s, "changed")
			if pending {
				checkContract(t, s.write(func(w *baseWrite) error {
					expected.Accepted = false
					return putSidecar(w, sidecarKey(contractInputNS, "R", "actor"), expected)
				}))
			}
			if _, err := c.Seal(context.Background(), b); err == nil {
				t.Fatal("S accepted unavailable or changed contract inputs")
			}
			if catalogState(t, c) != before {
				t.Fatal("failed S changed E0")
			}
		})
	}
}
func TestContractNamespacesRejectCorruptReferences(t *testing.T) {
	for _, name := range []string{"input-key", "input-value", "work-scope", "work-identity", "state-owner", "baseline-value", "receipt-key", "receipt-value", "stamp", "missing-stamp", "membership-kind", "missing-owner", "extra-accepted-key", "false-membership"} {
		t.Run(name, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "corrupt-"+name, "V1"), "One")
			s := b.Store.(*store)
			fillContractLedger(t, s, "one")
			checkContract(t, s.write(func(w *baseWrite) error {
				switch name {
				case "input-key":
					return putSidecar(w, sidecarKey(contractInputNS, "R"), graph.ContractInputState{InputVersion: "v", InputFingerprint: "f", Accepted: true})
				case "input-value":
					return putSidecar(w, sidecarKey(contractInputNS, "R", "actor"), graph.ContractInputState{RepoPrefix: "wrong", CheckoutID: "actor", InputVersion: "v", InputFingerprint: "f", Accepted: true})
				case "work-scope":
					return w.b.Delete(sidecarKey(contractWorkScopeNS, "R", "actor", "debt-one"), nil)
				case "work-identity":
					return putSidecar(w, sidecarKey(contractWorkNS, "debt-one"), workFixture("wrong"))
				case "state-owner":
					return putSidecar(w, sidecarKey(contractStateNS, "R"), graph.ContractState{RepoPrefix: "S"})
				case "baseline-value":
					return putSidecar(w, sidecarKey(contractBaselineNS, "R", "actor"), graph.ContractBoundaryReceiptBaseline{RepoPrefix: "R", CheckoutID: "actor"})
				case "receipt-key":
					return putSidecar(w, sidecarKey(contractReceiptNS, "R"), receiptFixture("a.go", "f"))
				case "receipt-value":
					return w.b.Set(sidecarKey(contractReceiptNS, "R", "actor", "nested/a.go"), []byte("null"), nil)
				case "stamp":
					return putSidecar(w, sidecarKey(contractReceiptStampNS, "R", "actor", "nested/a.go"), storage.ContractBoundaryReceiptStamp{FilePath: "nested/a.go", Fingerprint: "wrong", Accepted: true})
				case "missing-stamp":
					return w.b.Delete(sidecarKey(contractReceiptStampNS, "R", "actor", "nested/a.go"), nil)
				case "membership-kind":
					return putSidecar(w, sidecarKey(contractReceiptKeyNS, "invalid", "key", "R", "actor", "nested/a.go"), true)
				case "missing-owner":
					return w.b.Delete(sidecarKey(contractReceiptOwnerNS, "R", "actor", "nested/a.go", "lookup", "type:A"), nil)
				case "extra-accepted-key":
					if err := putSidecar(w, sidecarKey(contractReceiptOwnerNS, "R", "actor", "nested/a.go", "lookup", "extra"), true); err != nil {
						return err
					}
					return putSidecar(w, sidecarKey(contractReceiptKeyNS, "lookup", "extra", "R", "actor", "nested/a.go"), true)
				case "false-membership":
					return putSidecar(w, sidecarKey(contractReceiptKeyNS, "lookup", "type:A", "R", "actor", "nested/a.go"), false)
				}
				return nil
			}))
			if _, err := c.Seal(context.Background(), b); err == nil {
				t.Fatal("S certified corrupt contract namespace")
			}
			if len(c.manifest.Routes) != 0 {
				t.Fatal("corrupt namespace became servable")
			}
		})
	}
}
func TestFirstMapRefusesPendingContractAuthority(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "map-contract", "V1"), "One")
	fillContractLedger(t, b.Store.(*store), "one")
	candidate := publishBuild(t, c, b, changesFor(b.Version))
	dir := filepath.Join(c.root, "objects", candidate.reference.Seal)
	payload, err := openBase(filepath.Join(dir, "graph"))
	checkContract(t, err)
	state := graph.ContractInputState{RepoPrefix: "R", CheckoutID: "actor", InputVersion: "input-v1", InputFingerprint: "one", Accepted: false}
	checkContract(t, payload.write(func(w *baseWrite) error { return putSidecar(w, sidecarKey(contractInputNS, "R", "actor"), state) }))
	checkContract(t, payload.Close())
	reference := rewriteTestSeal(t, c, candidate.reference, func(seal *baseSeal) { files, err := payloadInventory(dir); checkContract(t, err); seal.Files = files })
	c.manifest.Versions[b.Version.key()] = reference
	pin, err := c.Open(context.Background(), "checkout-A")
	if err == nil {
		checkContract(t, pin.Release())
		t.Fatal("first map certified pending contract authority")
	}
	if len(c.mapped) != 0 || c.pins[reference.Seal] != 0 {
		t.Fatal("rejected contract map retained resources")
	}
}
