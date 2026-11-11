package store_pebble

import (
	"reflect"

	"github.com/zzet/gortex/internal/graph"
)

type edgeIdentity struct {
	from, to string
	kind     graph.EdgeKind
	file     string
	line     int
}

func identity(e *graph.Edge) edgeIdentity {
	return edgeIdentity{e.From, e.To, e.Kind, e.FilePath, e.Line}
}

type reindexMutation struct {
	old  edgeIdentity
	edge *graph.Edge
}
type reindexRow struct {
	id     uint64
	edge   *graph.Edge
	owners []uint64
}

func (r baseRows) owners(eid uint64) ([]uint64, error) {
	var owners []uint64
	err := r.scan(numberKey('W', eid), func(_, v []byte) (bool, error) {
		owner, err := parseLocal(v)
		if err == nil {
			owners = append(owners, owner)
		}
		return err == nil, err
	})
	return owners, err
}
func (r baseRows) lookupEdge(e *graph.Edge) (uint64, error) {
	key, err := r.edgeKey(e)
	if err != nil || key == nil {
		return 0, err
	}
	return r.local(key)
}
func (s *store) ReindexEdge(e *graph.Edge, oldTo string) {
	if e == nil || e.To == oldTo {
		return
	}
	s.ReindexEdges([]graph.EdgeReindex{{Edge: e, OldTo: oldTo}})
}
func (s *store) ReindexEdges(batch []graph.EdgeReindex) {
	// Match Store's per-chunk two-phase guarantee, without resident corpus maps.
	const chunkSize = 5000
	for start := 0; start < len(batch); start += chunkSize {
		end := min(start+chunkSize, len(batch))
		s.must(s.write(func(w *baseWrite) error { return w.reindex(batch[start:end]) }))
	}
}
func (w *baseWrite) reindex(batch []graph.EdgeReindex) error {
	var mutations []reindexMutation
	initial := make(map[edgeIdentity]reindexRow)
	keys := make(map[edgeIdentity]bool)
	for _, r := range batch {
		if r.Edge == nil {
			continue
		}
		old := *r.Edge
		old.To = r.OldTo
		if r.OldKind != "" {
			old.Kind = r.OldKind
		}
		if r.RefreshIdentity {
			if r.OldFrom != "" {
				old.From = r.OldFrom
			}
			old.FilePath = r.OldFilePath
			old.Line = r.OldLine
		}
		mutations = append(mutations, reindexMutation{identity(&old), r.Edge})
		for _, e := range []*graph.Edge{&old, r.Edge} {
			key := identity(e)
			if keys[key] {
				continue
			}
			keys[key] = true
			eid, err := w.lookupEdge(e)
			if err != nil {
				return err
			}
			if eid == 0 {
				continue
			}
			stored, err := w.edge(eid)
			if err != nil {
				return err
			}
			owners, err := w.owners(eid)
			if err != nil {
				return err
			}
			initial[key] = reindexRow{eid, stored, owners}
		}
	}
	state := make(map[edgeIdentity]reindexRow, len(initial)+len(mutations))
	for key, row := range initial {
		state[key] = row
	}
	moving := make(map[edgeIdentity]bool)
	for _, m := range mutations {
		if m.old != identity(m.edge) {
			moving[m.old] = true
			delete(state, m.old)
		}
	}
	for _, m := range mutations {
		next := identity(m.edge)
		row := initial[m.old]
		row.edge = m.edge
		if m.old == next {
			if !moving[m.old] {
				state[next] = row
			}
			continue
		}
		if _, stored := initial[m.old]; !stored {
			if intermediate, ok := state[m.old]; ok {
				row = intermediate
				row.edge = m.edge
			}
			delete(state, m.old)
		}
		if _, occupied := state[next]; !occupied {
			state[next] = row
		}
	}
	// Delete all old identities first. Swaps cannot overwrite a moving sibling.
	for key, before := range initial {
		after, remains := state[key]
		if remains && reflect.DeepEqual(before.edge, after.edge) {
			continue
		}
		if err := w.deleteEdge(before.id, before.edge); err != nil {
			return err
		}
	}
	for key, after := range state {
		before, existed := initial[key]
		if existed && reflect.DeepEqual(before.edge, after.edge) {
			continue
		}
		if graph.IsProxyID(after.edge.From) || graph.IsProxyID(after.edge.To) || graph.StructuralEdgeTargetInvalid(after.edge.Kind, after.edge.To) {
			continue
		}
		eid, err := w.next('e')
		if err != nil {
			return err
		}
		if err := w.putEdgeAt(after.edge, eid); err != nil {
			return err
		}
		if graph.IsUnresolvedTarget(after.edge.To) {
			if err := w.receiptAddedEdge(after.edge); err != nil {
				return err
			}
		}
		for _, owner := range after.owners {
			if err := w.b.Set(numberKey('W', eid, owner), localBytes(owner), nil); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *store) SetEdgeProvenance(e *graph.Edge, newOrigin string) bool {
	return s.SetEdgeProvenanceBatch([]graph.EdgeProvenanceUpdate{{Edge: e, NewOrigin: newOrigin}}) > 0
}
func (s *store) SetEdgeProvenanceBatch(batch []graph.EdgeProvenanceUpdate) int {
	changed := 0
	var applied []graph.EdgeProvenanceUpdate
	err := s.write(func(w *baseWrite) error {
		for _, update := range batch {
			if update.Edge == nil {
				continue
			}
			eid, err := w.lookupEdge(update.Edge)
			if err != nil {
				return err
			}
			if eid == 0 {
				continue
			}
			stored, err := w.edge(eid)
			if err != nil {
				return err
			}
			if stored.Origin == update.NewOrigin {
				continue
			}
			stored.Origin = update.NewOrigin
			stored.Tier = update.Edge.Tier
			if update.Edge.Tier != "" {
				stored.Tier = graph.ResolvedBy(update.NewOrigin)
			}
			from, err := w.local(logicalKey(stored.From))
			if err != nil {
				return err
			}
			to, err := w.local(logicalKey(stored.To))
			if err != nil {
				return err
			}
			raw, err := encodeEdge(stored, from, to, w.intern)
			if err != nil {
				return err
			}
			if err = w.b.Set(numberKey('E', eid), raw, nil); err != nil {
				return err
			}
			if err = w.bump([]byte{'g', 'v'}, 1); err != nil {
				return err
			}
			applied = append(applied, update)
			changed++
		}
		return nil
	})
	s.must(err)
	for _, update := range applied {
		update.Edge.Origin = update.NewOrigin
		if update.Edge.Tier != "" {
			update.Edge.Tier = graph.ResolvedBy(update.NewOrigin)
		}
	}
	return changed
}
