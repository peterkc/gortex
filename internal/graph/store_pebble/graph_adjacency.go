package store_pebble

import (
	"iter"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.InDegreeForNodes      = (*store)(nil)
	_ graph.EdgeAdjacencyForKinds = (*store)(nil)
)

func (s *store) InDegreeForNodes(ids []string) map[string]int {
	var selected []string
	for _, id := range uniqueStrings(ids) {
		if id != "" {
			selected = append(selected, id)
		}
	}
	if len(selected) == 0 {
		return nil
	}
	out := map[string]int{}
	s.read(func(r baseRows) error {
		for _, id := range selected {
			local, err := r.local(logicalKey(id))
			if err != nil {
				return err
			}
			if local == 0 {
				continue
			}
			count, _, err := r.adjacentCounts(numberKey('I', local), nil)
			if err != nil {
				return err
			}
			if count != 0 {
				out[id] = count
			}
		}
		return nil
	})
	return out
}
func (s *store) EdgeAdjacencyForKinds(edgeKinds []graph.EdgeKind, nodeKinds []graph.NodeKind) iter.Seq[[2]string] {
	selectedEdges := slices.Clone(edgeKinds)
	selectedNodes := make(map[graph.NodeKind]bool, len(nodeKinds))
	for _, kind := range nodeKinds {
		if kind != "" {
			selectedNodes[kind] = true
		}
	}
	return func(yield func([2]string) bool) {
		if len(selectedEdges) == 0 || len(selectedNodes) == 0 {
			return
		}
		s.read(func(r baseRows) error {
			ids, err := r.edgeKindLocals(selectedEdges)
			if err != nil {
				return err
			}
			for _, id := range ids {
				edge, err := r.edgeSummary(id)
				if err != nil {
					return err
				}
				from, err := r.nodeLocal(edge.From)
				if err != nil {
					return err
				}
				to, err := r.nodeLocal(edge.To)
				if err != nil {
					return err
				}
				if from == 0 || to == 0 {
					continue
				}
				source, err := r.nodeSummary(from)
				if err != nil {
					return err
				}
				target, err := r.nodeSummary(to)
				if err != nil {
					return err
				}
				if source == nil || target == nil || !selectedNodes[source.Kind] || !selectedNodes[target.Kind] {
					continue
				}
				if !yield([2]string{edge.From, edge.To}) {
					return nil
				}
			}
			return nil
		})
	}
}
