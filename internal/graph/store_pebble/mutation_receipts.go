package store_pebble

import (
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// Receipt boundaries and committed writes share store.mu. A window observes
// only this physical generation; no graph scan or work is added when none is open.
type mutationReceipts struct {
	next   graph.MutationReceiptToken
	active map[graph.MutationReceiptToken]*receiptWindow
}
type receiptWindow struct {
	receipt    graph.MutationReceipt
	ownsFanout bool
}
type receiptDelta struct {
	receipt     graph.MutationReceipt
	beforeNodes map[string]*graph.Node
}

var (
	_ graph.MutationReceiptStore   = (*store)(nil)
	_ graph.MutationFanoutRecorder = (*store)(nil)
)

func (s *store) BeginMutationReceipt() graph.MutationReceiptToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginMutationReceipt(false)
}
func (s *store) BeginMutationReceiptOwningFanout() graph.MutationReceiptToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginMutationReceipt(true)
}
func (s *store) beginMutationReceipt(ownsFanout bool) graph.MutationReceiptToken {
	if s.closed {
		s.must(invalid("receipt on closed store"))
	}
	if s.receipts.active == nil {
		s.receipts.active = make(map[graph.MutationReceiptToken]*receiptWindow)
	}
	for {
		s.receipts.next++
		if s.receipts.next != 0 && s.receipts.active[s.receipts.next] == nil {
			break
		}
	}
	token := s.receipts.next
	s.receipts.active[token] = &receiptWindow{receipt: graph.MutationReceipt{Complete: true}, ownsFanout: ownsFanout}
	return token
}
func (s *store) EndMutationReceipt(token graph.MutationReceiptToken) graph.MutationReceipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	window := s.receipts.active[token]
	if window == nil {
		return graph.MutationReceipt{IncompleteReason: "unknown_receipt_token"}
	}
	delete(s.receipts.active, token)
	receipt := window.receipt
	receipt.ChangedFiles = sortedReceiptValues(receipt.ChangedFiles)
	receipt.UnresolvedFiles = sortedReceiptValues(receipt.UnresolvedFiles)
	receipt.DefinitionFiles = sortedReceiptValues(receipt.DefinitionFiles)
	receipt.TargetNames = sortedReceiptValues(receipt.TargetNames)
	receipt.EvictedNames = sortedReceiptValues(receipt.EvictedNames)
	receipt.TargetIDs = sortedReceiptValues(receipt.TargetIDs)
	receipt.ImportCandidates = sortedReceiptValues(receipt.ImportCandidates)
	return receipt
}
func sortedReceiptValues(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	slices.Sort(values)
	values = slices.Compact(values)
	if values[0] == "" {
		values = values[1:]
	}
	if len(values) == 0 {
		return nil
	}
	return values
}
func (s *store) mergeReceipt(delta *receiptDelta) {
	if delta == nil {
		return
	}
	for _, window := range s.receipts.active {
		a, b := &window.receipt, delta.receipt
		if !b.Complete {
			a.Complete = false
			if a.IncompleteReason == "" {
				a.IncompleteReason = b.IncompleteReason
			}
		}
		a.ResolutionRelevant = a.ResolutionRelevant || b.ResolutionRelevant
		a.ChangedFiles = append(a.ChangedFiles, b.ChangedFiles...)
		a.UnresolvedFiles = append(a.UnresolvedFiles, b.UnresolvedFiles...)
		a.DefinitionFiles = append(a.DefinitionFiles, b.DefinitionFiles...)
		a.TargetNames = append(a.TargetNames, b.TargetNames...)
		a.EvictedNames = append(a.EvictedNames, b.EvictedNames...)
		a.TargetIDs = append(a.TargetIDs, b.TargetIDs...)
		a.ImportCandidates = append(a.ImportCandidates, b.ImportCandidates...)
	}
}
func (d *receiptDelta) incomplete(reason string) {
	if d == nil {
		return
	}
	d.receipt.Complete = false
	if d.receipt.IncompleteReason == "" {
		d.receipt.IncompleteReason = reason
	}
}
func (w *baseWrite) receiptNodeBefore(id string, old *graph.Node) {
	if w.receipt == nil {
		return
	}
	if _, found := w.receipt.beforeNodes[id]; !found {
		w.receipt.beforeNodes[id] = old
	}
}
func sameNodeResolutionIdentity(a, b *graph.Node) bool {
	return a != nil && a.Kind == b.Kind && a.Name == b.Name && a.QualName == b.QualName && a.FilePath == b.FilePath && a.RepoPrefix == b.RepoPrefix
}
func (w *baseWrite) finishReceiptNodes() error {
	if w.receipt == nil {
		return nil
	}
	for id, old := range w.receipt.beforeNodes {
		local, err := w.local(logicalKey(id))
		if err != nil {
			return err
		}
		final, err := w.node(local)
		if err != nil {
			return err
		}
		if sameNodeResolutionIdentity(old, final) {
			continue
		}
		oldDefinition := old != nil && graph.IsReferenceableSymbol(old.Kind)
		finalDefinition := graph.IsReferenceableSymbol(final.Kind)
		if !oldDefinition && !finalDefinition {
			continue
		}
		r := &w.receipt.receipt
		r.ResolutionRelevant = true
		r.TargetIDs = append(r.TargetIDs, id)
		r.TargetNames = append(r.TargetNames, final.Name, final.QualName)
		if final.FilePath != "" {
			r.DefinitionFiles = append(r.DefinitionFiles, final.FilePath)
		}
		if old != nil {
			r.TargetNames = append(r.TargetNames, old.Name, old.QualName)
			if old.FilePath != "" {
				r.DefinitionFiles = append(r.DefinitionFiles, old.FilePath)
			}
			for _, name := range []string{old.Name, old.QualName} {
				if !finalDefinition || name != final.Name {
					r.EvictedNames = append(r.EvictedNames, name)
				}
			}
		}
		if oldDefinition && old.FilePath == "" || finalDefinition && final.FilePath == "" {
			w.receipt.incomplete("node_write_without_exact_file")
		}
	}
	return nil
}
func (w *baseWrite) receiptAddedEdge(e *graph.Edge) error {
	if w.receipt == nil {
		return nil
	}
	file := e.FilePath
	if file == "" {
		local, err := w.local(logicalKey(e.From))
		if err != nil {
			return err
		}
		source, err := w.node(local)
		if err != nil {
			return err
		}
		if source != nil {
			file = source.FilePath
		}
	}
	r := &w.receipt.receipt
	r.TargetIDs = append(r.TargetIDs, e.To)
	name := graph.UnresolvedName(e.To)
	r.TargetNames = append(r.TargetNames, name)
	if e.Kind == graph.EdgeImports {
		candidate := name
		if candidate == "" {
			candidate = e.To
		}
		r.ImportCandidates = append(r.ImportCandidates, candidate, e.Alias)
	}
	if file != "" {
		r.ChangedFiles = append(r.ChangedFiles, file)
	}
	if !graph.IsUnresolvedTarget(e.To) {
		return nil
	}
	r.ResolutionRelevant = true
	if graph.HasRestubProvenance(e) {
		return nil
	}
	if file == "" {
		w.receipt.incomplete("edge_write_without_exact_file")
	} else {
		r.UnresolvedFiles = append(r.UnresolvedFiles, file)
	}
	return nil
}
func (s *store) RecordMutationFanoutTruncation(fact graph.ReceiptFanoutTruncation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, window := range s.receipts.active {
		if !window.ownsFanout {
			window.receipt.FanoutTruncations = graph.MergeReceiptFanoutTruncation(window.receipt.FanoutTruncations, fact)
		}
	}
}
func (s *store) RecordMutationFanoutTruncationIn(token graph.MutationReceiptToken, fact graph.ReceiptFanoutTruncation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if window := s.receipts.active[token]; window != nil {
		window.receipt.FanoutTruncations = graph.MergeReceiptFanoutTruncation(window.receipt.FanoutTruncations, fact)
	}
}
