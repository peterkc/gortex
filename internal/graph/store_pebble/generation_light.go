package store_pebble

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.NodeLightScanner = (*store)(nil)
var _ graph.LightEdgeScanner = (*store)(nil)

func (s *store) AllNodesLight() []*graph.Node {
	var out []*graph.Node
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		return r.visitNodeLocals([]byte{'N'}, func(local uint64) (bool, error) {
			n, err := r.nodeSummary(local)
			if err != nil {
				return false, err
			}
			if n == nil {
				return false, invalid("missing light node")
			}
			out = append(out, n)
			return true, nil
		})
	}))
	return out
}

func (s *store) AllEdgesLight(kinds ...graph.EdgeKind) []*graph.Edge {
	var out []*graph.Edge
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		var ids []uint64
		if len(kinds) == 0 {
			if err := r.visitEdgeLocals([]byte{'E'}, func(id uint64) (bool, error) { ids = append(ids, id); return true, nil }); err != nil {
				return err
			}
		} else {
			seen := make(map[graph.EdgeKind]bool, len(kinds))
			for _, kind := range kinds {
				if kind == "" || seen[kind] {
					continue
				}
				seen[kind] = true
				local, err := r.dictID(string(kind))
				if err != nil {
					return err
				}
				if local == 0 {
					continue
				}
				if err := r.visitEdgeLocals(numberKey('k', local), func(id uint64) (bool, error) { ids = append(ids, id); return true, nil }); err != nil {
					return err
				}
			}
			slices.Sort(ids)
		}
		for _, id := range ids {
			e, err := r.edgeSummary(id)
			if err != nil {
				return err
			}
			out = append(out, e)
		}
		return nil
	}))
	return out
}
