package store_pebble

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

func nodeKeys(n *graph.Node, local uint64, intern func(string) (uint64, error)) ([][]byte, []uint64, error) {
	values := []string{n.Name, n.QualName, n.FilePath, n.RepoPrefix, n.Language, string(n.Kind), dataClass(n)}
	ids := make([]uint64, len(values))
	for i, value := range values {
		id, err := intern(value)
		if err != nil {
			return nil, nil, err
		}
		ids[i] = id
	}
	name, qual, file, repo, lang, kind, class := ids[0], ids[1], ids[2], ids[3], ids[4], ids[5], ids[6]
	return [][]byte{numberKey('A', name, local), numberKey('Q', qual, local), numberKey('P', file, local), numberKey('R', repo, local), numberKey('B', repo, lang, local), numberKey('G', lang, local), numberKey('K', kind, local), numberKey('H', repo, class, local), numberKey('h', class, local), numberKey('J', name, repo, local)}, ids, nil
}
func dataClass(n *graph.Node) string { value, _ := n.Meta["data_class"].(string); return value }
func (w *baseWrite) nodeIndexes(n *graph.Node, local uint64, delta int) error {
	keys, ids, err := nodeKeys(n, local, w.intern)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if delta > 0 {
			err = w.b.Set(key, localBytes(local), nil)
		} else {
			err = w.b.Delete(key, nil)
		}
		if err != nil {
			return err
		}
	}
	for _, key := range [][]byte{numberKey('c', ids[3], 0), numberKey('C', ids[3], ids[5], ids[4]), {'g', 'n'}} {
		if err = w.bump(key, delta); err != nil {
			return err
		}
	}
	return nil
}
func (w *baseWrite) putNode(n *graph.Node) error {
	if n == nil || n.ID == "" || graph.IsProxyNode(n) {
		return nil
	}
	local, err := w.local(logicalKey(n.ID))
	if err != nil {
		return err
	}
	old, err := w.node(local)
	if err != nil {
		return err
	}
	w.receiptNodeBefore(n.ID, old)
	var incident map[uint64]*graph.Edge
	if local&terminalBit != 0 || old != nil && old.RepoPrefix != n.RepoPrefix {
		incident, err = w.incident(local)
		if err != nil {
			return err
		}
		for eid, e := range incident {
			if err = w.edgeIndexes(e, eid, -1); err != nil {
				return err
			}
		}
	}
	if old != nil {
		if err = w.nodeIndexes(old, local, -1); err != nil {
			return err
		}
	}
	if local == 0 || local&terminalBit != 0 {
		local, err = w.next('n')
		if err != nil {
			return err
		}
	}
	n, err = captureCloneNode(w, n)
	if err != nil {
		return err
	}
	raw, err := encodeNode(n, w.intern)
	if err != nil {
		return err
	}
	if err = w.b.Set(numberKey('N', local), raw, nil); err != nil {
		return err
	}
	if err = w.b.Set(logicalKey(n.ID), localBytes(local), nil); err != nil {
		return err
	}
	if err = w.nodeIndexes(n, local, 1); err != nil {
		return err
	}
	for eid, e := range incident {
		if err = w.putEdgeAt(e, eid); err != nil {
			return err
		}
	}
	w.bulkNodes++
	return nil
}
func (r baseRows) edgeKey(e *graph.Edge) ([]byte, error) {
	from, err := r.local(logicalKey(e.From))
	if err != nil {
		return nil, err
	}
	to, err := r.local(logicalKey(e.To))
	if err != nil {
		return nil, err
	}
	kind, err := r.dictID(string(e.Kind))
	if err != nil {
		return nil, err
	}
	file, err := r.dictID(e.FilePath)
	if err != nil {
		return nil, err
	}
	if from == 0 || to == 0 || kind == 0 || file == 0 {
		return nil, nil
	}
	return numberKey('X', from, to, kind, file, uint64(e.Line)), nil
}
func (w *baseWrite) edgeIndexes(e *graph.Edge, eid uint64, delta int) error {
	from, err := w.local(logicalKey(e.From))
	if err != nil {
		return err
	}
	to, err := w.local(logicalKey(e.To))
	if err != nil {
		return err
	}
	kind, err := w.intern(string(e.Kind))
	if err != nil {
		return err
	}
	file, err := w.intern(e.FilePath)
	if err != nil {
		return err
	}
	line := uint64(e.Line)
	keys := [][]byte{numberKey('X', from, to, kind, file, line), numberKey('O', from, kind, to, file, line, eid), numberKey('I', to, kind, from, file, line, eid), numberKey('k', kind, from, to, file, line, eid), numberKey('Y', from, line, kind, eid), numberKey('f', file, eid)}
	if graph.IsUnresolvedTarget(e.To) && !graph.IsFnValuePlaceholder(e.To) {
		keys = append(keys, numberKey('U', eid))
	}
	for _, key := range keys {
		if delta > 0 {
			err = w.b.Set(key, localBytes(eid), nil)
		} else {
			err = w.b.Delete(key, nil)
		}
		if err != nil {
			return err
		}
	}
	if externalTarget(e.To) {
		key := numberKey('Z', kind, file, to, eid)
		if delta > 0 {
			err = w.b.Set(key, localBytes(to), nil)
		} else {
			err = w.b.Delete(key, nil)
		}
		if err != nil {
			return err
		}
	}
	n, err := w.node(from)
	if err != nil {
		return err
	}
	if n != nil {
		repo, err := w.intern(n.RepoPrefix)
		if err != nil {
			return err
		}
		key := numberKey('r', repo, eid)
		if delta > 0 {
			err = w.b.Set(key, localBytes(eid), nil)
		} else {
			err = w.b.Delete(key, nil)
		}
		if err != nil {
			return err
		}
		if err = w.bump(numberKey('c', repo, 1), delta); err != nil {
			return err
		}
	}
	return w.bump([]byte{'g', 'e'}, delta)
}
func (w *baseWrite) putEdgeAt(e *graph.Edge, eid uint64) error {
	from, err := w.endpointLocal(e.From)
	if err != nil {
		return err
	}
	to, err := w.endpointLocal(e.To)
	if err != nil {
		return err
	}
	raw, err := encodeEdge(e, from, to, w.intern)
	if err != nil {
		return err
	}
	if err = w.b.Set(numberKey('E', eid), raw, nil); err != nil {
		return err
	}
	return w.edgeIndexes(e, eid, 1)
}
func (w *baseWrite) addEdge(e *graph.Edge) error {
	if e == nil || graph.IsProxyID(e.From) || graph.IsProxyID(e.To) || graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
		return nil
	}
	key, err := w.edgeKey(e)
	if err != nil {
		return err
	}
	if key != nil {
		existing, err := w.local(key)
		if err != nil || existing != 0 {
			return err
		}
	}
	eid, err := w.next('e')
	if err != nil {
		return err
	}
	if err := w.putEdgeAt(e, eid); err != nil {
		return err
	}
	w.bulkEdges++
	return w.receiptAddedEdge(e)
}
func (w *baseWrite) deleteEdge(eid uint64, e *graph.Edge) error {
	if err := w.edgeIndexes(e, eid, -1); err != nil {
		return err
	}
	if err := w.b.Delete(numberKey('E', eid), nil); err != nil {
		return err
	}
	owners, err := w.owners(eid)
	if err != nil {
		return err
	}
	for _, owner := range owners {
		if err := w.b.Delete(numberKey('W', eid, owner), nil); err != nil {
			return err
		}
	}
	return nil
}
func (r baseRows) incident(local uint64) (map[uint64]*graph.Edge, error) {
	out := make(map[uint64]*graph.Edge)
	for _, prefix := range [][]byte{numberKey('O', local), numberKey('I', local)} {
		err := r.scan(prefix, func(_, value []byte) (bool, error) {
			eid, err := parseLocal(value)
			if err != nil {
				return false, err
			}
			if out[eid] != nil {
				return true, nil
			}
			e, err := r.edge(eid)
			out[eid] = e
			return err == nil, err
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
func (s *store) AddNode(n *graph.Node) { s.AddBatch([]*graph.Node{n}, nil) }
func (s *store) AddEdge(e *graph.Edge) { s.AddBatch(nil, []*graph.Edge{e}) }
func (s *store) AddBatch(nodes []*graph.Node, edges []*graph.Edge) {
	s.must(s.AddBatchChecked(nodes, edges))
}
func (s *store) AddBatchChecked(nodes []*graph.Node, edges []*graph.Edge) error {
	return s.write(func(w *baseWrite) error {
		w.bulkBatch = len(nodes) != 0 || len(edges) != 0
		for _, n := range nodes {
			if err := w.putNode(n); err != nil {
				return err
			}
		}
		for _, e := range edges {
			if err := w.addEdge(e); err != nil {
				return err
			}
		}
		return nil
	})
}

// canonicalConflict is distinct from Store's historical INSERT-OR-IGNORE path.
// Stage sealing uses canonical contributions and must reject unequal payloads.
type canonicalConflict struct{ From, To string }

func (e *canonicalConflict) Error() string {
	return fmt.Sprintf("store_pebble: conflicting canonical edge %q -> %q", e.From, e.To)
}

type edgeContribution struct {
	Edge  *graph.Edge
	Owner string
}

func (s *store) addCanonicalEdges(contributions []edgeContribution) error {
	return s.write(func(w *baseWrite) error {
		for _, c := range contributions {
			if c.Edge == nil || c.Owner == "" {
				return invalid("canonical contribution requires an edge and owner")
			}
			e := c.Edge
			if graph.IsProxyID(e.From) || graph.IsProxyID(e.To) || graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
				return invalid("invalid canonical edge")
			}
			from, err := w.endpointLocal(e.From)
			if err != nil {
				return err
			}
			to, err := w.endpointLocal(e.To)
			if err != nil {
				return err
			}
			raw, err := encodeEdge(e, from, to, w.intern)
			if err != nil {
				return err
			}
			key, err := w.edgeKey(e)
			if err != nil {
				return err
			}
			eid, err := w.local(key)
			if err != nil {
				return err
			}
			if eid != 0 {
				previous, err := w.get(numberKey('E', eid))
				if err != nil {
					return err
				}
				if !bytes.Equal(raw, previous) {
					return &canonicalConflict{From: e.From, To: e.To}
				}
			} else {
				eid, err = w.next('e')
				if err != nil {
					return err
				}
				if err = w.putEdgeAt(e, eid); err != nil {
					return err
				}
				if err = w.receiptAddedEdge(e); err != nil {
					return err
				}
			}
			owner, err := w.intern(c.Owner)
			if err != nil {
				return err
			}
			if err = w.b.Set(numberKey('W', eid, owner), localBytes(owner), nil); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) RemoveEdge(from, to string, kind graph.EdgeKind) bool {
	changed := false
	err := s.write(func(w *baseWrite) error {
		f, err := w.local(logicalKey(from))
		if err != nil || f == 0 {
			return err
		}
		t, err := w.local(logicalKey(to))
		if err != nil || t == 0 {
			return err
		}
		k, err := w.dictID(string(kind))
		if err != nil || k == 0 {
			return err
		}
		return w.scan(numberKey('X', f, t, k), func(_, v []byte) (bool, error) {
			eid, err := parseLocal(v)
			if err != nil {
				return false, err
			}
			e, err := w.edge(eid)
			if err != nil {
				return false, err
			}
			err = w.deleteEdge(eid, e)
			w.receipt.incomplete("RemoveEdge")
			changed = true
			return err == nil, err
		})
	})
	s.must(err)
	return changed
}
func (s *store) evict(prefix byte, value string) (int, int) {
	nodesRemoved, edgesRemoved := 0, 0
	err := s.write(func(w *baseWrite) error {
		if prefix == 'P' {
			if err := deleteFileBindings(w, value); err != nil {
				return err
			}
		}
		if prefix == 'R' {
			if err := deleteBindings(w, sidecarKey(bindingNS, value)); err != nil {
				return err
			}
			if err := deleteSidecarPrefix(w, sidecarKey(fileFailureNS, value)); err != nil {
				return err
			}
		}
		id, err := w.dictID(value)
		if err != nil || id == 0 {
			return err
		}
		nodes := make(map[uint64]*graph.Node)
		edges := make(map[uint64]*graph.Edge)
		if err = w.scan(numberKey(prefix, id), func(_, v []byte) (bool, error) {
			local, err := parseLocal(v)
			if err != nil {
				return false, err
			}
			n, err := w.node(local)
			if err != nil {
				return false, err
			}
			nodes[local] = n
			if prefix != 'P' {
				adjacent, err := w.incident(local)
				if err != nil {
					return false, err
				}
				for eid, e := range adjacent {
					edges[eid] = e
				}
			}
			return true, nil
		}); err != nil {
			return err
		}
		if prefix == 'P' {
			nodes, err = w.fileEvictionNodes(map[string]bool{value: true}, nodes, edges)
			if err != nil {
				return err
			}
			for local := range nodes {
				adjacent, err := w.incident(local)
				if err != nil {
					return err
				}
				for eid, e := range adjacent {
					edges[eid] = e
				}
			}
		}
		for eid, e := range edges {
			if err = w.deleteEdge(eid, e); err != nil {
				return err
			}
			edgesRemoved++
		}
		for local, n := range nodes {
			if n == nil {
				return invalid("missing indexed node")
			}
			if prefix == 'P' {
				w.receiptEvictedNode(n)
			}
			if err = w.nodeIndexes(n, local, -1); err != nil {
				return err
			}
			if err = w.b.Delete(numberKey('N', local), nil); err != nil {
				return err
			}
			if err = w.b.Delete(logicalKey(n.ID), nil); err != nil {
				return err
			}
			nodesRemoved++
		}
		if prefix != 'P' && (nodesRemoved != 0 || edgesRemoved != 0) {
			w.receipt.incomplete("evict")
		}
		return nil
	})
	s.must(err)
	return nodesRemoved, edgesRemoved
}
func (s *store) EvictFile(path string) (int, int) { return s.evict('P', path) }
func (s *store) EvictRepo(repo string) (int, int) { return s.evict('R', repo) }

func keyWord(key []byte, position int) (uint64, error) {
	at := 1 + 8*position
	if len(key) < at+8 {
		return 0, invalid("index key width")
	}
	return binary.BigEndian.Uint64(key[at:]), nil
}
