package store_pebble

import (
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestMutationReceiptIdentityReplayAndFinalDuplicate(t *testing.T) {
	s := newBase(t)
	n := node("a", "Old", "old.go", "R", "go", graph.KindFunction)
	s.AddNode(n)
	token := s.BeginMutationReceipt()
	changed := *n
	changed.Name, changed.QualName, changed.FilePath = "New", "pkg.New", "new.go"
	// Only the final duplicate identity reaches the durable batch.
	intermediate := changed
	intermediate.Name, intermediate.FilePath = "Temporary", "temporary.go"
	s.AddBatch([]*graph.Node{&intermediate, &changed}, nil)
	got := s.EndMutationReceipt(token)
	if !got.Complete || !got.ResolutionRelevant || !slices.Equal(got.DefinitionFiles, []string{"new.go", "old.go"}) || !slices.Equal(got.EvictedNames, []string{"Old", "pkg.Old"}) || slices.Contains(got.TargetNames, "Temporary") {
		t.Fatalf("identity receipt = %+v", got)
	}
	token = s.BeginMutationReceipt()
	changed.Meta = map[string]any{"different_attribute": true}
	s.AddBatch([]*graph.Node{&changed, &changed}, nil)
	neutral := s.EndMutationReceipt(token)
	if !neutral.Complete || neutral.ResolutionRelevant || len(neutral.ResolutionFiles()) != 0 {
		t.Fatalf("attribute/replay receipt = %+v", neutral)
	}
	if stale := s.EndMutationReceipt(token); stale.Complete || stale.IncompleteReason != "unknown_receipt_token" {
		t.Fatal(stale)
	}
	if unknown := s.EndMutationReceipt(0); unknown.Complete {
		t.Fatal("unknown token accepted")
	}
	// Non-referenceable identities have no name-resolution effect.
	token = s.BeginMutationReceipt()
	s.AddNode(node("param", "p", "", "R", "go", graph.KindParam))
	if got := s.EndMutationReceipt(token); !got.Complete || got.ResolutionRelevant {
		t.Fatal(got)
	}
}

func TestMutationReceiptsOverlapIsolationAndFanout(t *testing.T) {
	s, other := newBase(t), newBase(t)
	outer := s.BeginMutationReceipt()
	s.AddNode(node("a", "A", "a.go", "R", "go", graph.KindFunction))
	inner := s.BeginMutationReceiptOwningFanout()
	other.AddNode(node("foreign", "Foreign", "foreign.go", "S", "go", graph.KindFunction))
	s.AddNode(node("b", "B", "b.go", "R", "go", graph.KindFunction))
	s.RecordMutationFanoutTruncation(graph.ReceiptFanoutTruncation{Pass: "broadcast", DroppedFiles: []string{"a.go"}})
	s.RecordMutationFanoutTruncationIn(inner, graph.ReceiptFanoutTruncation{Pass: "owned", DroppedFiles: []string{"b.go", "b.go"}})
	first := s.EndMutationReceipt(outer)
	if !slices.Equal(first.DefinitionFiles, []string{"a.go", "b.go"}) || len(first.FanoutTruncations) != 1 || first.FanoutTruncations[0].Pass != "broadcast" {
		t.Fatal(first)
	}
	first.DefinitionFiles[0] = "changed-by-caller"
	s.AddNode(node("c", "C", "c.go", "R", "go", graph.KindFunction))
	second := s.EndMutationReceipt(inner)
	if !slices.Equal(second.DefinitionFiles, []string{"b.go", "c.go"}) || len(second.FanoutTruncations) != 1 || second.FanoutTruncations[0].Pass != "owned" || second.FanoutTruncations[0].Dropped != 1 {
		t.Fatal(second)
	}
	// A fact arriving after End cannot revive a window.
	s.RecordMutationFanoutTruncationIn(inner, graph.ReceiptFanoutTruncation{Pass: "late", Dropped: 1})
}

func TestMutationReceiptRollbackPublishesNoEvents(t *testing.T) {
	s, err := openBase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	token := s.BeginMutationReceipt()
	bad := edge("a", "unresolved::Bad")
	bad.Confidence = math.NaN()
	err = s.AddBatchChecked([]*graph.Node{node("a", "A", "a.go", "R", "go", graph.KindFunction)}, []*graph.Edge{bad})
	if !errors.Is(err, storage.ErrCatalogInvalidValue) || s.NodeCount() != 0 {
		t.Fatal("batch did not roll back", err)
	}
	got := s.EndMutationReceipt(token)
	if !got.Complete || got.ResolutionRelevant || len(got.TargetIDs) != 0 {
		t.Fatalf("uncommitted receipt = %+v", got)
	}
	if err := s.Close(); err == nil {
		t.Fatal("close lost failure")
	}
}

func TestMutationReceiptEdgesReindexAndRefusals(t *testing.T) {
	for _, file := range []string{"calls.go", ""} {
		s := newBase(t)
		s.AddNode(node("a", "A", "source.go", "R", "go", graph.KindFunction))
		e := edge("a", "unresolved::Target")
		e.FilePath, e.Kind, e.Alias = file, graph.EdgeImports, "localAlias"
		token := s.BeginMutationReceipt()
		s.AddEdge(e)
		got := s.EndMutationReceipt(token)
		wantFile := file
		if wantFile == "" {
			wantFile = "source.go"
		}
		if !got.Complete || !got.ResolutionRelevant || !slices.Equal(got.UnresolvedFiles, []string{wantFile}) || !slices.Equal(got.ImportCandidates, []string{"Target", "localAlias"}) {
			t.Fatal(got)
		}
		token = s.BeginMutationReceipt()
		s.AddEdge(e)
		if got := s.EndMutationReceipt(token); !got.Complete || got.ResolutionRelevant || len(got.ChangedFiles) != 0 {
			t.Fatal("duplicate edge produced work", got)
		}
		resolved := *e
		resolved.To = "defined"
		token = s.BeginMutationReceipt()
		s.ReindexEdge(&resolved, e.To)
		if got := s.EndMutationReceipt(token); !got.Complete || got.ResolutionRelevant || len(got.ChangedFiles) != 0 {
			t.Fatal("resolved retarget produced work", got)
		}
		token = s.BeginMutationReceipt()
		s.ReindexEdge(e, resolved.To)
		if got := s.EndMutationReceipt(token); !got.Complete || !slices.Equal(got.UnresolvedFiles, []string{wantFile}) {
			t.Fatal("unresolved retarget lost work", got)
		}
		token = s.BeginMutationReceipt()
		if !s.RemoveEdge(e.From, e.To, e.Kind) {
			t.Fatal("remove failed")
		}
		if got := s.EndMutationReceipt(token); got.Complete || got.IncompleteReason != "RemoveEdge" {
			t.Fatal("remove claimed exactness", got)
		}
	}
	for _, kind := range []string{"edge", "node"} {
		s := newBase(t)
		token := s.BeginMutationReceipt()
		if kind == "edge" {
			e := edge("absent", "unresolved::Name")
			e.FilePath = ""
			s.AddEdge(e)
		} else {
			s.AddNode(node("a", "A", "", "R", "go", graph.KindFunction))
		}
		got := s.EndMutationReceipt(token)
		if got.Complete || !got.ResolutionRelevant || got.IncompleteReason == "" {
			t.Fatalf("missing file did not fail closed: %+v", got)
		}
	}
	for _, repo := range []bool{false, true} {
		s := newBase(t)
		s.AddNode(node("a", "A", "a.go", "R", "go", graph.KindFunction))
		token := s.BeginMutationReceipt()
		if repo {
			s.EvictRepo("R")
		} else {
			s.EvictFile("a.go")
		}
		got := s.EndMutationReceipt(token)
		if repo {
			if got.Complete || got.IncompleteReason != "evict" {
				t.Fatal(got)
			}
		} else if !got.Complete || !got.ResolutionRelevant || !slices.Equal(got.ChangedFiles, []string{"a.go"}) || !slices.Equal(got.DefinitionFiles, []string{"a.go"}) || !slices.Equal(got.TargetIDs, []string{"a"}) || !slices.Equal(got.EvictedNames, []string{"A", "pkg.A"}) {
			t.Fatal("file eviction lost its exact resolution frontier", got)
		}
	}
}

func TestMutationReceiptCanonicalAndRestubFrontiers(t *testing.T) {
	s := newBase(t)
	e := edge("absent", "unresolved::Target")
	e.Meta = map[string]any{"restub_prev_to": "defined", "restub_prev_origin": "before"}
	token := s.BeginMutationReceipt()
	if err := s.addCanonicalEdges([]edgeContribution{{Edge: e, Owner: "first"}, {Edge: e, Owner: "second"}}); err != nil {
		t.Fatal(err)
	}
	got := s.EndMutationReceipt(token)
	if !got.Complete || !got.ResolutionRelevant || len(got.UnresolvedFiles) != 0 || !slices.Equal(got.TargetIDs, []string{e.To}) || !slices.Equal(got.ChangedFiles, []string{e.FilePath}) {
		t.Fatal(got)
	}
	token = s.BeginMutationReceipt()
	s.RemoveEdge("missing", "also-missing", graph.EdgeCalls)
	s.EvictFile("missing.go")
	if got := s.EndMutationReceipt(token); !got.Complete || got.ResolutionRelevant {
		t.Fatal("absent mutations were not neutral", got)
	}
}

func TestMutationReceiptBoundaryIncludesCommittedWrite(t *testing.T) {
	s := newBase(t)
	token := s.BeginMutationReceipt()
	held, release, written, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1), make(chan graph.MutationReceipt, 1)
	go func() {
		written <- s.write(func(w *baseWrite) error {
			close(held)
			<-release
			return w.putNode(node("a", "A", "a.go", "R", "go", graph.KindFunction))
		})
	}()
	select {
	case <-held:
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}
	go func() { ended <- s.EndMutationReceipt(token) }()
	select {
	case got := <-ended:
		close(release)
		if err := <-written; err != nil {
			t.Error(err)
		}
		t.Fatalf("End overtook active write: %+v", got)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("writer did not finish")
	}
	select {
	case got := <-ended:
		if !got.Complete || !slices.Equal(got.DefinitionFiles, []string{"a.go"}) {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("receipt did not finish")
	}
}

func TestEdgePersistenceExactFieldsAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "base")
	s, err := openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	e := edge("a", "b")
	decoy := *e
	decoy.Line++
	s.AddBatch(nil, []*graph.Edge{e, &decoy})
	before := s.AllEdges()
	token := s.BeginMutationReceipt()
	update := *e
	update.Confidence, update.ConfidenceLabel, update.Origin, update.Tier = .33, "confirmed", "new", "compiler"
	update.Meta = map[string]any{"opaque": "kept", "contract_meta": map[string]any{"status_codes": []int{200}}}
	update.Context, update.CrossRepo, update.Alias = "not-allowed", false, "not-allowed"
	s.PersistEdgeAttributesBatch([]*graph.Edge{nil, &update})
	missing := update
	missing.Line = 999
	s.PersistEdgeAttributes(&missing)
	stamped := update
	stamped.Confidence = .99
	stamped.Meta = map[string]any{graph.EdgeMetaResolveTerminal: true, graph.EdgeMetaResolveTerminalReason: "external", "opaque": "not-allowed"}
	s.PersistEdgeTerminalStamps([]*graph.Edge{nil, &missing, &stamped})
	got := s.GetOutEdges("a")[0]
	want := *e
	want.Confidence, want.ConfidenceLabel, want.Origin, want.Tier = .33, "confirmed", "new", "compiler"
	want.Meta = map[string]any{"opaque": "kept", "contract_meta": map[string]any{"status_codes": []int{200}}, graph.EdgeMetaResolveTerminal: true, graph.EdgeMetaResolveTerminalReason: "external"}
	if !reflect.DeepEqual(got, &want) {
		t.Fatalf("persisted=%+v want=%+v", got, want)
	}
	if !reflect.DeepEqual(s.GetOutEdges("a")[1], before[1]) {
		t.Fatal("neighbor identity changed")
	}
	// Nil and duplicate inputs are last-wins. Invalid stamp types clear old stamps.
	cleared := update
	cleared.Meta = map[string]any{graph.EdgeMetaResolveTerminal: "bad", graph.EdgeMetaResolveTerminalReason: 9}
	s.PersistEdgeTerminalStamps([]*graph.Edge{&stamped, &cleared})
	delete(want.Meta, graph.EdgeMetaResolveTerminal)
	delete(want.Meta, graph.EdgeMetaResolveTerminalReason)
	s.PersistEdgeAttributes(nil)
	s.PersistEdgeAttributesBatch(nil)
	s.PersistEdgeTerminalStamps(nil)
	if got := s.EndMutationReceipt(token); !got.Complete || got.ResolutionRelevant || len(got.ChangedFiles) != 0 {
		t.Fatal("attributes produced resolver work", got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.GetOutEdges("a")[0]; !reflect.DeepEqual(got, &want) {
		t.Fatalf("reopen lost persisted fields: %+v", got)
	}
	if stale := s.EndMutationReceipt(token); stale.Complete {
		t.Fatal("restart revived observation window")
	}
}
