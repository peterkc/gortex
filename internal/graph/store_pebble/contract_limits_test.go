package store_pebble

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestOversizedEncodedContractReceiptDoesNotPoisonWriter(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	large := receiptFixture("large.go", "large")
	large.Scope.Causes = []string{strings.Repeat("x", 4*contractReceiptPayloadLimit)}
	before := sidecarsForTest(t, s)
	err := s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{receiptFixture("first.go", "first"), large})
	if !errors.Is(err, errContractReceiptLimit) || s.Err() != nil {
		t.Fatalf("encoded-row refusal poisoned writer: err=%v retained=%v", err, s.Err())
	}
	if !reflect.DeepEqual(before, sidecarsForTest(t, s)) {
		t.Fatal("encoded-row refusal left partial receipt/membership rows")
	}
	checkContract(t, s.SetContractBoundaryReceiptsContext(ctx, []graph.ContractBoundaryReceipt{receiptFixture("valid.go", "valid")}))
	row, known, err := s.ContractBoundaryReceiptContext(ctx, "R", "", "valid.go")
	if err != nil || !known || row == nil || row.Fingerprint != "valid" {
		t.Fatalf("valid write after refusal failed: %+v, %v, %v", row, known, err)
	}
}

func TestPendingContractWorkCapCountsOnlyPending(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	for start := 0; start <= contractWorkLimit; start += 1024 {
		var rows []graph.ContractWork
		for i := start; i < min(start+1024, contractWorkLimit+1); i++ {
			row := workFixture("complete-" + strconv.Itoa(i))
			row.State = graph.ContractWorkComplete
			rows = append(rows, row)
		}
		checkContract(t, s.SetContractWork(ctx, rows))
	}
	if rows, err := s.PendingContractWorkForScopeContext(ctx, "R", ""); err != nil || rows != nil {
		t.Fatalf("complete scope must return nil pending work: count=%d nil=%v err=%v", len(rows), rows == nil, err)
	}
	pending := []graph.ContractWork{workFixture("pending-a"), workFixture("pending-b")}
	checkContract(t, s.SetContractWork(ctx, pending))
	rows, err := s.PendingContractWorkForScopeContext(ctx, "R", "")
	if err != nil || !reflect.DeepEqual(rows, pending) {
		t.Fatalf("pending rows beyond completed history = %+v, %v", rows, err)
	}
	if rows, err := s.ContractWorkForScopeContext(ctx, "R", ""); !errors.Is(err, errContractWorkLimit) || rows != nil {
		t.Fatalf("all-work cap was lost: count=%d err=%v", len(rows), err)
	}
}

func TestFileEvictionReceiptRejectsPathlessDefinition(t *testing.T) {
	s := newBase(t)
	n := node("pathless", "Pathless", "", "R", "go", graph.KindFunction)
	s.AddNode(n)
	token := s.BeginMutationReceipt()
	removed, _ := s.EvictFile("")
	got := s.EndMutationReceipt(token)
	if removed != 1 || got.Complete || got.IncompleteReason != "evicted_node_without_exact_file" || !slices.Equal(got.TargetIDs, []string{n.ID}) || len(got.DefinitionFiles) != 0 {
		t.Fatalf("pathless node claimed exact frontier: removed=%d receipt=%+v", removed, got)
	}
}

func TestFileEvictionReceiptIncludesDoomedContractInAnotherFile(t *testing.T) {
	s := newBase(t)
	owner := node("owner", "Owner", "owner.go", "R", "go", graph.KindFunction)
	contract := node("contract", "GET /a", "contract.go", "R", "contract", graph.KindContract)
	contract.Meta = map[string]any{"contract_owner_record": true}
	e := edge(owner.ID, contract.ID)
	e.Kind, e.FilePath, e.CrossRepo = graph.EdgeProvides, "owner.go", false
	s.AddBatch([]*graph.Node{owner, contract}, []*graph.Edge{e})
	token := s.BeginMutationReceipt()
	removed, edges := s.EvictFile("owner.go")
	got := s.EndMutationReceipt(token)
	if removed != 2 || edges != 1 || s.GetNode(contract.ID) != nil || got.Complete || got.IncompleteReason != "evicted_import_candidate_kind" || !slices.Equal(got.ChangedFiles, []string{"contract.go", "owner.go"}) || !slices.Equal(got.DefinitionFiles, []string{"owner.go"}) || !slices.Equal(got.TargetIDs, []string{"owner"}) {
		t.Fatalf("doomed cross-file contract frontier: removed=%d edges=%d receipt=%+v", removed, edges, got)
	}
}
