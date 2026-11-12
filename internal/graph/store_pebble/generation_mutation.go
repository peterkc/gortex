package store_pebble

import "github.com/zzet/gortex/internal/graph"

var _ graph.ExactEdgeBatchRemover = (*store)(nil)

// RemoveEdgesExact removes full logical identities in one native batch. The
// existing identity index keeps same-endpoint sibling call sites independent.
func (s *store) RemoveEdgesExact(edges []*graph.Edge) int {
	var wanted []*graph.Edge
	for _, edge := range edges {
		if edge != nil {
			wanted = append(wanted, edge)
		}
	}
	if len(wanted) == 0 {
		return 0
	}
	removed := 0
	err := s.write(func(w *baseWrite) error {
		for _, edge := range wanted {
			id, err := w.lookupEdge(edge)
			if err != nil {
				return err
			}
			if id == 0 {
				continue
			}
			stored, err := w.edge(id)
			if err != nil {
				return err
			}
			if err := w.deleteEdge(id, stored); err != nil {
				return err
			}
			removed++
		}
		if removed > 0 {
			w.receipt.incomplete("RemoveEdgesExact")
		}
		return nil
	})
	s.must(err)
	return removed
}

// AnnounceCheckoutRefresh retains write demand while a checkout builds. Native
// full bases have no chain-fold lane to distinguish from ordinary write demand.
func (s *store) AnnounceCheckoutRefresh() func() { return s.AnnounceWrite() }

// RequestWALReclaim is a no-op for the SQLite-specific reclaim hint: Pebble
// manages its own WAL. Slice 5 must revisit native retirement/flush needs.
func (s *store) RequestWALReclaim() {}
