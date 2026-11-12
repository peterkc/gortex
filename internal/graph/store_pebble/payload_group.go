package store_pebble

import (
	"context"
	"encoding/json"
	"github.com/zzet/gortex/internal/graph"
)

var _ graph.FileBatchEvicter = (*store)(nil)

// GetRepoNodesLight keeps SQLite's promoted structural fields, not its opaque
// metadata blob. Whole-graph AllNodesLight intentionally remains header-only.
func (s *store) GetRepoNodesLight(repo string) []*graph.Node {
	var out []*graph.Node
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		nodes, err := r.nodeLookup('R', repo)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			meta := map[string]any{}
			for _, key := range []string{"signature", "visibility", "doc", "return_type", "data_class", "semantic_type", "semantic_source", "clone_sig", "entry_point_kind"} {
				if v, ok := n.Meta[key].(string); ok {
					meta[key] = v
				}
			}
			for _, key := range []string{"external", "is_async", "is_static", "is_abstract", "is_exported", "entry_point"} {
				if v, ok := n.Meta[key].(bool); ok {
					meta[key] = v
				}
			}
			switch v := n.Meta["updated_at"].(type) {
			case int:
				meta["updated_at"] = int64(v)
			case int64:
				meta["updated_at"] = v
			case float64:
				meta["updated_at"] = int64(v)
			case json.Number:
				if i, err := v.Int64(); err == nil {
					meta["updated_at"] = i
				}
			}
			n.Meta = nil
			if len(meta) != 0 {
				n.Meta = meta
			}
			out = append(out, n)
		}
		return nil
	}))
	return out
}

func (s *store) EvictFiles(files []string) (int, int) {
	paths := make(map[string]bool, len(files))
	for _, path := range files {
		if path != "" {
			paths[path] = true
		}
	}
	return s.evictFiles(paths)
}

func (s *store) evictFiles(paths map[string]bool) (nodesRemoved, edgesRemoved int) {
	if len(paths) == 0 {
		return 0, 0
	}
	s.must(s.write(func(w *baseWrite) error {
		nodes := map[uint64]*graph.Node{}
		edges := map[uint64]*graph.Edge{}
		for path := range paths {
			if err := deleteFileBindings(w, path); err != nil {
				return err
			}
			id, err := w.dictID(path)
			if err != nil {
				return err
			}
			if id == 0 {
				continue
			}
			if err := w.scan(numberKey('P', id), func(_, raw []byte) (bool, error) {
				local, err := parseLocal(raw)
				if err != nil {
					return false, err
				}
				n, err := w.node(local)
				if err != nil {
					return false, err
				}
				nodes[local] = n
				return true, nil
			}); err != nil {
				return err
			}
		}
		var err error
		nodes, err = w.fileEvictionNodes(paths, nodes, edges)
		if err != nil {
			return err
		}
		for local := range nodes {
			adjacent, err := w.incident(local)
			if err != nil {
				return err
			}
			for id, edge := range adjacent {
				edges[id] = edge
			}
		}
		for id, edge := range edges {
			if err := w.deleteEdge(id, edge); err != nil {
				return err
			}
			edgesRemoved++
		}
		for local, node := range nodes {
			w.receiptEvictedNode(node)
			if err := w.nodeIndexes(node, local, -1); err != nil {
				return err
			}
			if err := w.b.Delete(numberKey('N', local), nil); err != nil {
				return err
			}
			if err := w.b.Delete(logicalKey(node.ID), nil); err != nil {
				return err
			}
			nodesRemoved++
		}
		return nil
	}))
	return nodesRemoved, edgesRemoved
}
