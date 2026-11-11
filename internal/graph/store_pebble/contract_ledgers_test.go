package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func receiptFixture(file, fingerprint string) graph.ContractBoundaryReceipt {
	return graph.ContractBoundaryReceipt{RepoPrefix: "R", FilePath: file, Version: "boundary-v1", Fingerprint: fingerprint, SourceFingerprint: "source-" + fingerprint, Payload: []byte(`{"contracts":["GET /a"]}`), LookupKeys: []string{"type:A"}, ProducedKeys: []string{"route:/a"}, Scope: graph.ContractWorkScope{Groups: []graph.ContractWorkGroup{{WorkspaceID: "ws", ProjectID: "project", ContractID: "http::/a"}}, SymbolIDs: []string{"R:a"}, Causes: []string{"changed"}}}
}
func workFixture(token string) graph.ContractWork {
	return graph.ContractWork{Token: token, RepoPrefix: "R", FilePath: "R/a.go", InputVersion: "input-v1", InputFingerprint: "input-1", State: graph.ContractWorkPending, Scope: graph.ContractWorkScope{Deleted: true, LookupKeys: []string{"type:A"}, SymbolIDs: []string{"R:a"}}}
}
func checkContract(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestContractPrimaryInputAndReceiptAcceptance(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	state := graph.ContractInputState{RepoPrefix: "R", InputVersion: "input-v1", InputFingerprint: "input-1"}
	a, b := receiptFixture("a.go", "a"), receiptFixture("b.go", "b")
	checkContract(t, s.BeginContractInputMutationWithReceiptsContext(ctx, nil, state, []graph.ContractWork{workFixture("debt")}, []graph.ContractBoundaryReceipt{a, b}))
	actual, found, err := s.ContractInputStateContext(ctx, "R", "")
	if err != nil || !found || actual != state {
		t.Fatalf("pending input=%+v found=%v err=%v", actual, found, err)
	}
	before := sidecarsForTest(t, s)
	wrong := b
	wrong.Payload = []byte("wrong")
	if err = s.AcceptContractInputMutationWithReceiptsContext(ctx, state, []graph.ContractBoundaryReceipt{a, wrong}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("mismatched receipt=%v", err)
	}
	if !reflect.DeepEqual(before, sidecarsForTest(t, s)) || s.Err() != nil {
		t.Fatal("rejected acceptance changed rows or poisoned writer")
	}
	wrongState := state
	wrongState.InputFingerprint = "other"
	if err = s.AcceptContractInputMutationWithReceiptsContext(ctx, wrongState, []graph.ContractBoundaryReceipt{a, b}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("mismatched state=%v", err)
	}
	if !reflect.DeepEqual(before, sidecarsForTest(t, s)) {
		t.Fatal("state conflict partially accepted receipts")
	}
	checkContract(t, s.AcceptContractInputMutationWithReceiptsContext(ctx, state, []graph.ContractBoundaryReceipt{a, b}))
	actual, found, err = s.ContractInputStateContext(ctx, "R", "")
	if err != nil || !found || !actual.Accepted {
		t.Fatalf("accepted input=%+v %v %v", actual, found, err)
	}
	row, known, err := s.ContractBoundaryReceiptContext(ctx, "R", "", "a.go")
	if err != nil || !known || !row.Accepted {
		t.Fatalf("accepted receipt=%+v %v %v", row, known, err)
	}
	if len(s.OpenContractCoreWindows("R")) != 0 {
		t.Fatal("committed acceptance left core windows open")
	}
	if err = s.AcceptContractInputMutationWithReceiptsContext(ctx, state, []graph.ContractBoundaryReceipt{a, b}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("duplicate acceptance=%v", err)
	}
	if err = s.SetContractInputStateWithWorkContext(ctx, nil, state, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("primary accepted ahead of core=%v", err)
	}
	next := state
	next.InputFingerprint = "input-2"
	checkContract(t, s.BeginContractInputMutationContext(ctx, &actual, next, nil))
	checkContract(t, s.AcceptContractInputMutationWithBaselineContext(ctx, next, graph.ContractBoundaryReceiptBaseline{RepoPrefix: "R", Version: "boundary-v1", Fingerprint: "complete"}))
	row, known, err = s.ContractBoundaryReceiptForVersionContext(ctx, "R", "", "absent.go", "boundary-v1")
	if err != nil || !known || row != nil {
		t.Fatalf("accepted baseline absence=%+v %v %v", row, known, err)
	}
}
func sidecarsForTest(t *testing.T, s *store) map[string]string {
	t.Helper()
	out := map[string]string{}
	checkContract(t, s.readContext(context.Background(), func(r baseRows) error {
		return r.scan([]byte{sidecarPrefix}, func(key, raw []byte) (bool, error) { out[string(key)] = string(raw); return true, nil })
	}))
	return out
}
func TestContractWorkTokensAndScopes(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	a, b, c := workFixture("a"), workFixture("b"), workFixture("c")
	b.CheckoutID = "linked"
	c.RepoPrefix = "S"
	checkContract(t, s.SetContractWork(ctx, []graph.ContractWork{c, b, a}))
	got, err := s.ContractWorkForScopeContext(ctx, "R", "")
	if err != nil || !reflect.DeepEqual(got, []graph.ContractWork{a}) {
		t.Fatalf("exact scope=%+v %v", got, err)
	}
	before := sidecarsForTest(t, s)
	bad := a
	bad.InputFingerprint = "changed"
	if err = s.SetContractWork(ctx, []graph.ContractWork{workFixture("new"), bad}); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("changed token=%v", err)
	}
	if !reflect.DeepEqual(before, sidecarsForTest(t, s)) || s.Err() != nil {
		t.Fatal("token rejection leaked a prefix or poisoned writer")
	}
	empty := workFixture("empty")
	empty.RepoPrefix = "empty"
	empty.Scope = graph.ContractWorkScope{}
	checkContract(t, s.SetContractWork(ctx, []graph.ContractWork{empty}))
	empty.Scope.SymbolIDs = []string{}
	checkContract(t, s.SetContractWork(ctx, []graph.ContractWork{empty}))
	a.State = graph.ContractWorkComplete
	checkContract(t, s.SetContractWork(ctx, []graph.ContractWork{a}))
	a.State = graph.ContractWorkPending
	if err = s.SetContractWork(ctx, []graph.ContractWork{a}); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("withdrew acknowledgment=%v", err)
	}
	got, err = s.PendingContractWorkForScopeContext(ctx, "R", "")
	if err != nil || len(got) != 0 {
		t.Fatalf("physical pending=%+v %v", got, err)
	}
	all, err := s.ContractWorkContext(ctx)
	if err != nil || len(all) != 4 || all[0].State != graph.ContractWorkComplete {
		t.Fatalf("token rows=%+v %v", all, err)
	}
	all[1].Scope.LookupKeys[0] = "caller"
	reread, err := s.ContractWorkContext(ctx)
	if err != nil || reread[1].Scope.LookupKeys[0] != "type:A" {
		t.Fatalf("read alias=%+v %v", reread, err)
	}
	for _, rows := range [][]graph.ContractWork{{a, a}, {{}}, {{Token: "x", FilePath: "f", InputVersion: "v", InputFingerprint: "f", OriginGeneration: -1, State: graph.ContractWorkPending}}} {
		if err = s.SetContractWork(ctx, rows); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatalf("invalid work=%v", err)
		}
	}
}
func TestContractReceiptPendingMemberships(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	a := receiptFixture("nested/a.go", "1")
	a.LookupKeys = []string{"old", "old"}
	a.ProducedKeys = []string{"produce-old"}
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{a}))
	checkContract(t, s.AcceptContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{a}))
	b := receiptFixture(a.FilePath, "2")
	b.LookupKeys = []string{"middle"}
	b.ProducedKeys = []string{"produce-middle"}
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{b}))
	c := receiptFixture(a.FilePath, "3")
	c.LookupKeys = []string{"new"}
	c.ProducedKeys = []string{"produce-new"}
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{c}))
	row, known, err := s.ContractBoundaryReceiptContext(ctx, "R", "", a.FilePath)
	if err != nil || !known || row.Fingerprint != "3" || row.Previous == nil || row.Previous.Fingerprint != "1" || row.Previous.Previous != nil {
		t.Fatalf("accepted predecessor=%+v known=%v err=%v", row, known, err)
	}
	for _, key := range []string{"old", "middle", "new"} {
		rows, e := s.ContractBoundaryReceiptsForLookupKeysContext(ctx, []string{key, key}, 1)
		if e != nil || len(rows) != 1 || rows[0].Fingerprint != "3" {
			t.Fatalf("staged union %q=%+v %v", key, rows, e)
		}
	}
	checkContract(t, s.AcceptContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{c}))
	for _, key := range []string{"old", "middle"} {
		rows, e := s.ContractBoundaryReceiptsForLookupKeysContext(ctx, []string{key}, 1)
		if e != nil || len(rows) != 0 {
			t.Fatalf("obsolete membership %q=%+v %v", key, rows, e)
		}
	}
	rows, err := s.ContractBoundaryReceiptsForProducedKeysContext(ctx, []string{"produce-new", "produce-old"}, 1)
	if err != nil || len(rows) != 1 || !rows[0].Accepted || rows[0].Previous != nil {
		t.Fatalf("accepted membership=%+v %v", rows, err)
	}
	// Opaque tuple parts are exact, not slash-separated paths or namespaces.
	other := receiptFixture("nested/a.go", "S")
	other.RepoPrefix = "R/linked"
	other.CheckoutID = "actor/x"
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{other}))
	separate, known, err := s.ContractBoundaryReceiptContext(ctx, "R/linked", "actor/x", "nested/a.go")
	if err != nil || !known || separate.Fingerprint != "S" {
		t.Fatalf("tuple collision=%+v %v %v", separate, known, err)
	}
	row, _, err = s.ContractBoundaryReceiptContext(ctx, "R", "", a.FilePath)
	if err != nil || row.Fingerprint != "3" {
		t.Fatalf("foreign receipt changed owner=%+v %v", row, err)
	}
	row.Payload[0] = 'x'
	row.Scope.SymbolIDs[0] = "mutated"
	row, _, err = s.ContractBoundaryReceiptContext(ctx, "R", "", a.FilePath)
	if err != nil || row.Payload[0] != '{' || row.Scope.SymbolIDs[0] != "R:a" {
		t.Fatalf("detached receipt=%+v %v", row, err)
	}
}
func TestContractReceiptBaselineAndInputRefusals(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	if row, known, err := s.ContractBoundaryReceiptContext(ctx, "R", "", "missing"); err != nil || known || row != nil {
		t.Fatalf("unknown absence=%+v %v %v", row, known, err)
	}
	checkContract(t, s.SetContractBoundaryReceiptBaselineContext(ctx, graph.ContractBoundaryReceiptBaseline{RepoPrefix: "R", Version: "v1", Fingerprint: "complete"}))
	for _, version := range []string{"v1", "v2"} {
		row, known, err := s.ContractBoundaryReceiptForVersionContext(ctx, "R", "", "missing", version)
		if err != nil || row != nil || known != (version == "v1") {
			t.Fatalf("baseline version %q=%+v %v %v", version, row, known, err)
		}
	}
	row := receiptFixture("a.go", "1")
	invalid := []graph.ContractBoundaryReceipt{row}
	invalid[0].Accepted = true
	if err := s.SetContractBoundaryReceiptsContext(ctx, invalid); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("primary acceptance=%v", err)
	}
	if err := s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row, row}); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("duplicate owner=%v", err)
	}
	for _, field := range []string{"path", "version", "fingerprint", "source", "key", "oversize", "key-limit"} {
		bad := receiptFixture("b.go", "bad")
		switch field {
		case "path":
			bad.FilePath = ""
		case "version":
			bad.Version = ""
		case "fingerprint":
			bad.Fingerprint = ""
		case "source":
			bad.SourceFingerprint = ""
		case "key":
			bad.LookupKeys = []string{""}
		case "oversize":
			bad.Payload = make([]byte, contractReceiptPayloadLimit+1)
		case "key-limit":
			bad.LookupKeys = make([]string, contractReceiptKeyLimit+1)
		}
		if err := s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row, bad}); err == nil {
			t.Fatalf("accepted %s", field)
		}
	}
	if s.Err() != nil {
		t.Fatal("invalid input poisoned writer")
	}
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	paths, err := s.ContractBoundaryReceiptsForPathsContext(ctx, "R", "", []string{"a.go", "a.go", "missing"})
	if err != nil || len(paths) != 2 || paths["missing"] != nil || paths["a.go"] == nil {
		t.Fatalf("path result=%v %v", paths, err)
	}
	if got, err := s.ContractBoundaryReceiptsForPathsContext(ctx, "R", "", make([]string, 65)); !errors.Is(err, errContractReceiptLimit) || got != nil {
		t.Fatalf("path cap=%v %v", got, err)
	}
	if _, err := s.ContractBoundaryReceiptsForLookupKeysContext(ctx, []string{""}, 1); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("query key=%v", err)
	}
	if _, _, err := s.ContractBoundaryReceiptForVersionContext(ctx, "R", "", "a.go", ""); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("empty version=%v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.SetContractWork(canceled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled write=%v", err)
	}
	//nolint:staticcheck // nil is deliberately invalid contract input.
	if err := s.SetContractWork(nil, nil); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatalf("nil context=%v", err)
	}
	if got, err := s.ContractWorkContext(canceled); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("cancelled read=%v %v", got, err)
	}
}
func TestContractReceiptObservations(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	now := time.Unix(100, 0)
	s.contractWrites.now = func() time.Time { return now }
	row := receiptFixture("a.go", "same")
	_, event := s.ContractReceiptEvents()
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	select {
	case <-event:
	default:
		t.Fatal("receipt completion did not signal")
	}
	seq1 := s.ContractReceiptWriteSeqs("R", "", []string{"a.go"})
	if seq1["a.go"] != 1 {
		t.Fatalf("seq=%v", seq1)
	}
	begun, done := s.ContractReceiptWriteSample("R")
	if begun != 1 || done != 1 {
		t.Fatalf("bracket=%d,%d", begun, done)
	}
	window := s.OpenContractCoreWindows("R")
	if len(window) != 1 || !window[0].OpenedAt.Equal(now) {
		t.Fatalf("window=%+v", window)
	}
	_, orphanEvent := s.ContractCoreOrphanEvents()
	s.OrphanContractCoreWrites("R", "", seq1)
	select {
	case <-orphanEvent:
	default:
		t.Fatal("orphan did not signal")
	}
	if len(s.OrphanedContractCoreWindows("R")) != 1 {
		t.Fatal("orphan mark absent")
	}
	now = now.Add(time.Second)
	s.EndContractCoreWrites("R", "", seq1)
	if closed, found := s.ContractCoreWindowClosedAt("R", "", "a.go", 1); !found || !closed.Equal(now) {
		t.Fatalf("exact close=%v %v", closed, found)
	}
	if len(s.OrphanedContractCoreWindows("R")) != 0 {
		t.Fatal("closed orphan retained")
	}
	now = now.Add(2 * time.Second)
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	seq2 := s.ContractReceiptWriteSeqs("R", "", []string{"a.go"})
	s.EndContractCoreWrites("R", "", seq1)
	s.SettleContractReceiptWrites("R", "", seq1)
	s.OrphanContractCoreWrites("R", "", seq1)
	state := s.ContractReceiptWriteStates("R", "", []string{"a.go", "missing"})
	if state["a.go"].Seq != 2 || !state["a.go"].Writing || state["a.go"].Settled || state["missing"].Seq != 0 {
		t.Fatalf("stale sequence affected newer window=%v", state)
	}
	gaps := s.ContractCoreWindowGaps("R", []string{"a.go"}, time.Unix(0, 0))
	if len(gaps) != 1 || gaps[0].Quiet != 2*time.Second || gaps[0].OpenPrev != time.Second {
		t.Fatalf("gaps=%+v", gaps)
	}
	if got := s.ContractCoreWindowGaps("R", []string{"a.go"}, now.Add(time.Second)); len(got) != 0 {
		t.Fatalf("gap time bound=%+v", got)
	}
	now = now.Add(time.Second)
	s.SettleContractReceiptWrites("R", "", seq2)
	if state = s.ContractReceiptWriteStates("R", "", []string{"a.go"}); !state["a.go"].Settled || state["a.go"].Writing {
		t.Fatalf("settle=%v", state)
	}
	last, found := s.ContractCoreWindowLastClose("R", "", "a.go", now.Add(-time.Nanosecond))
	if !found || last.OpenerSeq != 1 {
		t.Fatalf("last close time bound=%+v %v", last, found)
	}
	// An exact same-identity rewrite still moves the sequence and invalidates proof.
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	wrong := row
	wrong.Fingerprint = "wrong"
	if err := s.AcceptContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{wrong}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("failed accept=%v", err)
	}
	if len(s.OpenContractCoreWindows("R")) != 1 {
		t.Fatal("rollback closed the core window")
	}
	for i := 0; i < 20; i++ {
		seq := s.ContractReceiptWriteSeqs("R", "", []string{"a.go"})
		now = now.Add(time.Second)
		s.EndContractCoreWrites("R", "", seq)
		now = now.Add(time.Second)
		checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	}
	if got := s.ContractCoreWindowGaps("R", []string{"a.go"}, time.Time{}); len(got) != contractCoreWindowGapRing {
		t.Fatalf("unbounded gap history=%d", len(got))
	}
	if _, found := s.ContractCoreWindowClosedAt("R", "", "a.go", 1); found {
		t.Fatal("pruned close substituted a newer close")
	}
}
func TestContractLedgerRestartAndNoPartialProof(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "base")
	s, err := openBase(path)
	checkContract(t, err)
	a, b := workFixture("a"), workFixture("b")
	checkContract(t, s.SetContractWork(ctx, []graph.ContractWork{a, b}))
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{receiptFixture("a.go", "1")}))
	checkContract(t, s.Close())
	s, err = openBase(path)
	checkContract(t, err)
	defer func() { checkContract(t, s.Close()) }()
	got, err := s.ContractWorkContext(ctx)
	if err != nil || !reflect.DeepEqual(got, []graph.ContractWork{a, b}) {
		t.Fatalf("reopened work=%+v %v", got, err)
	}
	if seq := s.ContractReceiptWriteSeqs("R", "", []string{"a.go"}); seq["a.go"] != 0 || len(s.OpenContractCoreWindows("R")) != 0 {
		t.Fatal("restart revived process-local proof")
	}
	// Stamps do not load opaque receipt payloads.
	checkContract(t, s.write(func(w *baseWrite) error {
		return w.b.Set(sidecarKey(contractReceiptNS, "R", "", "a.go"), []byte("{"), nil)
	}))
	stamps, err := s.ContractBoundaryReceiptStampsContext(ctx, "R", "", []string{"a.go"})
	if err != nil || stamps["a.go"].Fingerprint != "1" {
		t.Fatalf("stamp read hydrated payload=%v %v", stamps, err)
	}
	checkContract(t, s.write(func(w *baseWrite) error { return w.b.Set(sidecarKey(contractWorkNS, "b"), []byte("{"), nil) }))
	if got, err = s.ContractWorkContext(ctx); err == nil || got != nil {
		t.Fatalf("partial work proof=%+v %v", got, err)
	}
	if got, err = s.ContractWorkForScopeContext(ctx, "R", ""); err == nil || got != nil {
		t.Fatalf("partial scoped proof=%+v %v", got, err)
	}
	if rows, err := s.ContractBoundaryReceiptsForPathsContext(ctx, "R", "", []string{"a.go"}); err == nil || rows != nil {
		t.Fatalf("partial receipt proof=%v %v", rows, err)
	}
	checkContract(t, s.Close())
	if _, found, err := s.ContractInputStateContext(ctx, "R", ""); err == nil || found {
		t.Fatalf("closed proof=%v %v", found, err)
	}
}
func TestContractReceiptMembershipAndWorkCaps(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	row := receiptFixture("a.go", "1")
	row.LookupKeys = make([]string, contractReceiptKeyLimit)
	row.ProducedKeys = nil
	for i := range row.LookupKeys {
		row.LookupKeys[i] = fmt.Sprintf("k%04d", i)
	}
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{row}))
	unknown := receiptFixture("a.go", "2")
	unknown.LookupKeys = []string{graph.ContractBoundaryUnknownMembershipKey}
	unknown.ProducedKeys = nil
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{unknown}))
	keys := append(slices.Clone(row.LookupKeys), graph.ContractBoundaryUnknownMembershipKey)
	rows, err := s.ContractBoundaryReceiptsForLookupKeysContext(ctx, keys, 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("reserved unknown membership=%d %v", len(rows), err)
	}
	extra := receiptFixture("a.go", "3")
	extra.LookupKeys = []string{"extra"}
	extra.ProducedKeys = nil
	if err = s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{extra}); !errors.Is(err, errContractReceiptLimit) {
		t.Fatalf("unbounded union=%v", err)
	}
	got, _, err := s.ContractBoundaryReceiptContext(ctx, "R", "", "a.go")
	if err != nil || got.Fingerprint != "2" {
		t.Fatalf("union cap changed receipt=%+v %v", got, err)
	}
	if _, err = s.ContractBoundaryReceiptsForProducedKeysContext(ctx, keys, 1); !errors.Is(err, errContractReceiptLimit) {
		t.Fatalf("produced sentinel exception=%v", err)
	}
	if err = s.SetContractWork(ctx, make([]graph.ContractWork, contractWorkLimit+1)); !errors.Is(err, errContractWorkLimit) {
		t.Fatalf("work batch cap=%v", err)
	}
	var capped *lifecycleError
	if !errors.As(err, &capped) || capped.Kind != resourceCap {
		t.Fatalf("work cap lost resource kind: %v", err)
	}
	if !errors.As(errContractReceiptLimit, &capped) || capped.Kind != resourceCap {
		t.Fatalf("receipt cap lost resource kind: %v", errContractReceiptLimit)
	}
	// A bounded indexed query refuses truncation rather than returning a proof subset.
	other := receiptFixture("other.go", "x")
	other.LookupKeys = []string{"k0000"}
	other.ProducedKeys = nil
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{other}))
	if rows, err = s.ContractBoundaryReceiptsForLookupKeysContext(ctx, []string{"k0000"}, 1); !errors.Is(err, errContractReceiptLimit) || rows != nil {
		t.Fatalf("partial limited receipt=%v %v", rows, err)
	}
}

func TestContractWriteObservationBracketsTheNativeBatch(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	row := receiptFixture("a.go", "1")
	err := s.contractWrite(ctx, []graph.ContractBoundaryReceipt{row}, contractCoreWindowOpened, func(w *baseWrite) error {
		begun, done := s.ContractReceiptWriteSample("R")
		if begun != 1 || done != 0 {
			t.Fatalf("batch not bracketed=%d,%d", begun, done)
		}
		if err := setContractReceipts(w, []graph.ContractBoundaryReceipt{row}); err != nil {
			return err
		}
		return storage.ErrCatalogStaleGuard
	})
	if !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("rollback=%v", err)
	}
	begun, done := s.ContractReceiptWriteSample("R")
	if begun != 1 || done != 1 {
		t.Fatalf("rollback not ended=%d,%d", begun, done)
	}
	if rows, err := s.ContractBoundaryReceiptsForPathsContext(ctx, "R", "", []string{"a.go"}); err != nil || rows["a.go"] != nil {
		t.Fatalf("rollback leaked row=%+v %v", rows, err)
	}
	if s.Err() != nil {
		t.Fatal("semantic rollback poisoned writer")
	}
}

func TestCorruptContractWriteRetainsFailure(t *testing.T) {
	s, err := openBase(filepath.Join(t.TempDir(), "base"))
	checkContract(t, err)
	row := receiptFixture("a.go", "one")
	checkContract(t, s.SetContractBoundaryReceiptsContext(context.Background(), []graph.ContractBoundaryReceipt{row}))
	wrong := row
	wrong.RepoPrefix = "foreign"
	checkContract(t, s.write(func(w *baseWrite) error { return putSidecar(w, sidecarKey(contractReceiptNS, "R", "", "a.go"), wrong) }))
	err = s.SetContractBoundaryReceiptsContext(context.Background(), []graph.ContractBoundaryReceipt{row})
	if !errors.Is(err, storage.ErrCatalogInvalidValue) || s.Err() == nil {
		t.Fatalf("stored corruption became an ordinary semantic rejection: err=%v retained=%v", err, s.Err())
	}
	if err = s.Close(); err == nil {
		t.Fatal("close lost corrupt-write failure")
	}
}
