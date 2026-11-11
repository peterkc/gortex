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

	changedFiles, unresolvedFiles, definitionFiles         receiptValues
	targetNames, evictedNames, targetIDs, importCandidates receiptValues
}
type receiptValues map[string]struct{}

func (v *receiptValues) add(values ...string) {
	for _, value := range values {
		if value == "" {
			continue
		}
		if *v == nil {
			*v = make(receiptValues)
		}
		(*v)[value] = struct{}{}
	}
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
	receipt.ChangedFiles = sortedReceiptValues(window.changedFiles)
	receipt.UnresolvedFiles = sortedReceiptValues(window.unresolvedFiles)
	receipt.DefinitionFiles = sortedReceiptValues(window.definitionFiles)
	receipt.TargetNames = sortedReceiptValues(window.targetNames)
	receipt.EvictedNames = sortedReceiptValues(window.evictedNames)
	receipt.TargetIDs = sortedReceiptValues(window.targetIDs)
	receipt.ImportCandidates = sortedReceiptValues(window.importCandidates)
	return receipt
}
func sortedReceiptValues(values receiptValues) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	slices.Sort(out)
	return out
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
		window.changedFiles.add(b.ChangedFiles...)
		window.unresolvedFiles.add(b.UnresolvedFiles...)
		window.definitionFiles.add(b.DefinitionFiles...)
		window.targetNames.add(b.TargetNames...)
		window.evictedNames.add(b.EvictedNames...)
		window.targetIDs.add(b.TargetIDs...)
		window.importCandidates.add(b.ImportCandidates...)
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

// A receipt describes the resolution frontier, including candidates that vanish.
// Deleting unrelated incident edges does not make that frontier less exact.
func (w *baseWrite) receiptEvictedNode(n *graph.Node) {
	if w.receipt == nil {
		return
	}
	r := &w.receipt.receipt
	if n.FilePath != "" {
		r.ChangedFiles = append(r.ChangedFiles, n.FilePath)
	}
	names, exact := graph.ReceiptNamesForEvictedSymbol(n.Kind, n.Name, n.QualName)
	if !exact {
		r.ResolutionRelevant = true
		w.receipt.incomplete("evicted_import_candidate_kind")
		return
	}
	if len(names) == 0 && !graph.EvictedNodeNeedsResolutionFrontier(n.Kind) {
		return
	}
	r.ResolutionRelevant = true
	r.TargetIDs = append(r.TargetIDs, n.ID)
	r.TargetNames = append(r.TargetNames, names...)
	r.EvictedNames = append(r.EvictedNames, names...)
	if n.FilePath == "" {
		w.receipt.incomplete("evicted_node_without_exact_file")
	} else {
		r.DefinitionFiles = append(r.DefinitionFiles, n.FilePath)
	}
}
