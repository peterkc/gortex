package store_pebble

import (
	"context"
	"github.com/zzet/gortex/internal/graph"
	"iter"
	"math"
	"slices"
)

var (
	_ graph.NodesByKindsScanner  = (*store)(nil)
	_ graph.EdgesByKindsScanner  = (*store)(nil)
	_ graph.NodeIDsByKinds       = (*store)(nil)
	_ graph.InEdgeCounter        = (*store)(nil)
	_ graph.EdgeKindCounter      = (*store)(nil)
	_ graph.NodeDegreeAggregator = (*store)(nil)
	_ graph.NodeFanAggregator    = (*store)(nil)
)

func (s *store) NodesByKinds(kinds []graph.NodeKind) []*graph.Node {
	out, err := s.NodesByKindsContext(context.Background(), kinds)
	s.must(err)
	return out
}
func (s *store) NodeIDsByKinds(kinds []graph.NodeKind) []string {
	var selected []graph.NodeKind
	for _, kind := range kinds {
		if kind != "" {
			selected = append(selected, kind)
		}
	}
	out, _, err := s.NodeIDsByKindsBoundedContext(context.Background(), selected, math.MaxInt)
	s.must(err)
	return out
}
func (r baseRows) edgeKindLocals(kinds []graph.EdgeKind) ([]uint64, error) {
	var ids []uint64
	seen := map[graph.EdgeKind]bool{}
	for _, kind := range kinds {
		if kind == "" || seen[kind] {
			continue
		}
		seen[kind] = true
		id, err := r.dictID(string(kind))
		if err != nil {
			return nil, err
		}
		if id == 0 {
			continue
		}
		if err := r.visitEdgeLocals(numberKey('k', id), func(id uint64) (bool, error) { ids = append(ids, id); return true, nil }); err != nil {
			return nil, err
		}
	}
	slices.Sort(ids)
	return ids, nil
}
func (s *store) EdgesByKinds(kinds []graph.EdgeKind) iter.Seq[*graph.Edge] {
	selected := slices.Clone(kinds)
	return func(yield func(*graph.Edge) bool) {
		s.read(func(r baseRows) error {
			ids, err := r.edgeKindLocals(selected)
			if err != nil {
				return err
			}
			for _, id := range ids {
				edge, err := r.edge(id)
				if err != nil {
					return err
				}
				if !yield(edge) {
					break
				}
			}
			return nil
		})
	}
}
func (s *store) InEdgeCountsByKind(kinds []graph.EdgeKind) map[string]int {
	if len(kinds) == 0 {
		return nil
	}
	out := map[string]int{}
	s.read(func(r baseRows) error {
		ids, err := r.edgeKindLocals(kinds)
		if err != nil {
			return err
		}
		for _, id := range ids {
			edge, err := r.edgeSummary(id)
			if err != nil {
				return err
			}
			out[edge.To]++
		}
		return nil
	})
	return out
}
func (s *store) EdgeKindCounts() map[graph.EdgeKind]int {
	out := map[graph.EdgeKind]int{}
	s.read(func(r baseRows) error {
		counts := map[uint64]int{}
		if err := r.scan([]byte{'k'}, func(key, _ []byte) (bool, error) {
			id, err := keyWord(key, 0)
			if err != nil {
				return false, err
			}
			counts[id]++
			return true, nil
		}); err != nil {
			return err
		}
		for id, count := range counts {
			kind, err := r.text(id)
			if err != nil {
				return err
			}
			out[graph.EdgeKind(kind)] = count
		}
		return nil
	})
	return out
}
func (r baseRows) selectedEdgeKindIDs(kinds []graph.EdgeKind) (map[uint64]bool, error) {
	selected := map[uint64]bool{}
	for _, kind := range kinds {
		if kind == "" {
			continue
		}
		id, err := r.dictID(string(kind))
		if err != nil {
			return nil, err
		}
		if id != 0 {
			selected[id] = true
		}
	}
	return selected, nil
}
func (r baseRows) adjacentCounts(prefix []byte, kinds map[uint64]bool) (total, selected int, err error) {
	err = r.scan(prefix, func(key, _ []byte) (bool, error) {
		kindID, err := keyWord(key, 1)
		if err != nil {
			return false, err
		}
		total++
		if kinds[kindID] {
			selected++
		}
		return true, nil
	})
	return
}
func (s *store) NodeDegreeCounts(ids []string, kinds []graph.EdgeKind) []graph.NodeDegreeRow {
	var out []graph.NodeDegreeRow
	s.read(func(r baseRows) error {
		selected, err := r.selectedEdgeKindIDs(kinds)
		if err != nil {
			return err
		}
		for _, id := range uniqueStrings(ids) {
			if id == "" {
				continue
			}
			local, err := r.local(logicalKey(id))
			if err != nil {
				return err
			}
			if local == 0 || local&terminalBit != 0 {
				continue
			}
			incoming, usage, err := r.adjacentCounts(numberKey('I', local), selected)
			if err != nil {
				return err
			}
			outgoing, _, err := r.adjacentCounts(numberKey('O', local), nil)
			if err != nil {
				return err
			}
			out = append(out, graph.NodeDegreeRow{NodeID: id, InCount: incoming, OutCount: outgoing, UsageInCount: usage})
		}
		return nil
	})
	return out
}
func (s *store) NodeFanCounts(ids []string, inKinds, outKinds []graph.EdgeKind) []graph.NodeFanRow {
	var out []graph.NodeFanRow
	s.read(func(r baseRows) error {
		incomingKinds, err := r.selectedEdgeKindIDs(inKinds)
		if err != nil {
			return err
		}
		outgoingKinds, err := r.selectedEdgeKindIDs(outKinds)
		if err != nil {
			return err
		}
		for _, id := range uniqueStrings(ids) {
			if id == "" {
				continue
			}
			local, err := r.local(logicalKey(id))
			if err != nil {
				return err
			}
			if local == 0 || local&terminalBit != 0 {
				continue
			}
			_, incoming, err := r.adjacentCounts(numberKey('I', local), incomingKinds)
			if err != nil {
				return err
			}
			_, outgoing, err := r.adjacentCounts(numberKey('O', local), outgoingKinds)
			if err != nil {
				return err
			}
			out = append(out, graph.NodeFanRow{NodeID: id, FanIn: incoming, FanOut: outgoing})
		}
		return nil
	})
	return out
}
