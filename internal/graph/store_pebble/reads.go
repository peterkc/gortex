package store_pebble

import (
	"cmp"
	"iter"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func externalTarget(id string) bool {
	return strings.HasPrefix(id, "dep::") || strings.HasPrefix(id, "external::") || strings.HasPrefix(id, "stdlib::") || strings.Contains(id, "::stdlib::") || strings.HasPrefix(id, "external-call::")
}
func (r baseRows) visitNodes(prefix []byte, yield func(*graph.Node) bool) error {
	return r.scan(prefix, func(key, v []byte) (bool, error) {
		var local uint64
		var err error
		if prefix[0] == 'N' {
			local, err = keyWord(key, 0)
		} else {
			local, err = parseLocal(v)
		}
		if err != nil {
			return false, err
		}
		n, err := r.node(local)
		if err != nil {
			return false, err
		}
		if n == nil {
			return false, invalid("missing indexed node")
		}
		return yield(n), nil
	})
}
func (r baseRows) visitEdges(prefix []byte, yield func(*graph.Edge) bool) error {
	return r.scan(prefix, func(key, v []byte) (bool, error) {
		var eid uint64
		var err error
		if prefix[0] == 'E' {
			eid, err = keyWord(key, 0)
		} else {
			eid, err = parseLocal(v)
		}
		if err != nil {
			return false, err
		}
		e, err := r.edge(eid)
		if err != nil {
			return false, err
		}
		return yield(e), nil
	})
}
func (r baseRows) nodeLookup(prefix byte, values ...string) ([]*graph.Node, error) {
	ids := make([]uint64, len(values))
	for i, value := range values {
		id, err := r.dictID(value)
		if err != nil || id == 0 {
			return nil, err
		}
		ids[i] = id
	}
	var nodes []*graph.Node
	err := r.visitNodes(numberKey(prefix, ids...), func(n *graph.Node) bool { nodes = append(nodes, n); return true })
	slices.SortFunc(nodes, func(a, b *graph.Node) int { return strings.Compare(a.ID, b.ID) })
	return nodes, err
}
func (s *store) nodes(prefix byte, values ...string) []*graph.Node {
	var out []*graph.Node
	s.read(func(r baseRows) error { var err error; out, err = r.nodeLookup(prefix, values...); return err })
	return out
}
func (s *store) GetNode(id string) *graph.Node {
	var n *graph.Node
	s.read(func(r baseRows) error {
		local, err := r.local(logicalKey(id))
		if err != nil || local == 0 || local&terminalBit != 0 {
			return err
		}
		n, err = r.node(local)
		return err
	})
	return n
}
func (s *store) GetNodeByQualName(name string) *graph.Node {
	if name == "" {
		return nil
	}
	nodes := s.nodes('Q', name)
	if len(nodes) == 0 {
		return nil
	}
	return nodes[0]
}
func (s *store) FindNodesByName(name string) []*graph.Node { return s.nodes('A', name) }
func (s *store) FindNodesByNameInRepo(name, repo string) []*graph.Node {
	return s.nodes('J', name, repo)
}
func (s *store) GetFileNodes(path string) []*graph.Node { return s.nodes('P', path) }
func (s *store) GetRepoNodes(repo string) []*graph.Node { return s.nodes('R', repo) }
func (s *store) GetRepoNodesByLanguage(repo, language string) []*graph.Node {
	if language == "" {
		return nil
	}
	return s.nodes('B', repo, language)
}
func (s *store) GetNodesByLanguage(language string) []*graph.Node {
	if language == "" {
		return nil
	}
	return s.nodes('G', language)
}
func (s *store) GetRepoNonContentNodes(repo string) []*graph.Node {
	var nodes []*graph.Node
	s.read(func(r baseRows) error {
		content, err := r.dictID("content")
		if err != nil {
			return err
		}
		prefix := []byte{'h'}
		classPos := 0
		if repo != "" {
			id, err := r.dictID(repo)
			if err != nil || id == 0 {
				return err
			}
			prefix = numberKey('H', id)
			classPos = 1
		}
		return r.scan(prefix, func(key, v []byte) (bool, error) {
			class, err := keyWord(key, classPos)
			if err != nil {
				return false, err
			}
			if class == content {
				return true, nil
			}
			local, err := parseLocal(v)
			if err != nil {
				return false, err
			}
			n, err := r.node(local)
			if err != nil {
				return false, err
			}
			if n == nil {
				return false, invalid("missing indexed node")
			}
			nodes = append(nodes, n)
			return true, nil
		})
	})
	return nodes
}
func (s *store) FindNodesByNameContaining(substr string, limit int) []*graph.Node {
	if substr == "" {
		return nil
	}
	needle := strings.ToLower(substr)
	var nodes []*graph.Node
	s.read(func(r baseRows) error {
		return r.scan([]byte{'A'}, func(key, v []byte) (bool, error) {
			nameID, err := keyWord(key, 0)
			if err != nil {
				return false, err
			}
			name, err := r.text(nameID)
			if err != nil {
				return false, err
			}
			if !strings.Contains(strings.ToLower(name), needle) {
				return true, nil
			}
			local, err := parseLocal(v)
			if err != nil {
				return false, err
			}
			n, err := r.node(local)
			if err != nil {
				return false, err
			}
			if n == nil {
				return false, invalid("missing indexed node")
			}
			nodes = append(nodes, n)
			return limit <= 0 || len(nodes) < limit, nil
		})
	})
	return nodes
}
func (s *store) GetNodesByIDs(ids []string) map[string]*graph.Node {
	out := make(map[string]*graph.Node)
	s.read(func(r baseRows) error {
		for _, id := range ids {
			if id == "" || out[id] != nil {
				continue
			}
			local, err := r.local(logicalKey(id))
			if err != nil {
				return err
			}
			if local == 0 || local&terminalBit != 0 {
				continue
			}
			n, err := r.node(local)
			if err != nil {
				return err
			}
			if n != nil {
				out[id] = n
			}
		}
		return nil
	})
	return out
}
func (s *store) nodeBatches(prefix byte, values []string) map[string][]*graph.Node {
	out := make(map[string][]*graph.Node)
	s.read(func(r baseRows) error {
		for _, value := range values {
			if value == "" || out[value] != nil {
				continue
			}
			nodes, err := r.nodeLookup(prefix, value)
			if err != nil {
				return err
			}
			if len(nodes) > 0 {
				out[value] = nodes
			}
		}
		return nil
	})
	return out
}
func (s *store) GetNodesByQualNames(names []string) map[string][]*graph.Node {
	return s.nodeBatches('Q', names)
}
func (s *store) FindNodesByNames(names []string) map[string][]*graph.Node {
	return s.nodeBatches('A', names)
}
func (s *store) GetFileNodesByPaths(paths []string) map[string][]*graph.Node {
	return s.nodeBatches('P', paths)
}
func (s *store) adjacency(prefix byte, ids []string) map[string][]*graph.Edge {
	out := make(map[string][]*graph.Edge)
	s.read(func(r baseRows) error {
		for _, id := range ids {
			if id == "" || out[id] != nil {
				continue
			}
			local, err := r.local(logicalKey(id))
			if err != nil {
				return err
			}
			if local == 0 {
				continue
			}
			var rows []reindexRow
			err = r.scan(numberKey(prefix, local), func(_, v []byte) (bool, error) {
				eid, err := parseLocal(v)
				if err != nil {
					return false, err
				}
				e, err := r.edge(eid)
				rows = append(rows, reindexRow{id: eid, edge: e})
				return err == nil, err
			})
			if err == nil {
				slices.SortFunc(rows, func(a, b reindexRow) int {
					if prefix == 'O' {
						if order := cmp.Compare(a.edge.Line, b.edge.Line); order != 0 {
							return order
						}
					} else if order := cmp.Compare(a.edge.Kind, b.edge.Kind); order != 0 {
						return order
					}
					return cmp.Compare(a.id, b.id)
				})
				for _, row := range rows {
					out[id] = append(out[id], row.edge)
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	return out
}
func (s *store) GetOutEdges(id string) []*graph.Edge { return s.adjacency('O', []string{id})[id] }
func (s *store) GetInEdges(id string) []*graph.Edge  { return s.adjacency('I', []string{id})[id] }
func (s *store) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return s.adjacency('O', ids)
}
func (s *store) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return s.adjacency('I', ids)
}
func (s *store) GetRepoEdges(repo string) []*graph.Edge {
	if repo == "" {
		return nil
	}
	var out []*graph.Edge
	s.read(func(r baseRows) error {
		id, err := r.dictID(repo)
		if err != nil || id == 0 {
			return err
		}
		return r.visitEdges(numberKey('r', id), func(e *graph.Edge) bool { out = append(out, e); return true })
	})
	return out
}
func (s *store) AllNodes() []*graph.Node {
	var out []*graph.Node
	s.read(func(r baseRows) error {
		return r.visitNodes([]byte{'N'}, func(n *graph.Node) bool { out = append(out, n); return true })
	})
	return out
}
func (s *store) AllEdges() []*graph.Edge {
	var out []*graph.Edge
	s.read(func(r baseRows) error {
		return r.visitEdges([]byte{'E'}, func(e *graph.Edge) bool { out = append(out, e); return true })
	})
	return out
}
func (s *store) NodesByKind(kind graph.NodeKind) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		s.read(func(r baseRows) error {
			id, err := r.dictID(string(kind))
			if err != nil || id == 0 {
				return err
			}
			return r.visitNodes(numberKey('K', id), yield)
		})
	}
}
func (s *store) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		s.read(func(r baseRows) error {
			id, err := r.dictID(string(kind))
			if err != nil || id == 0 {
				return err
			}
			return r.visitEdges(numberKey('k', id), yield)
		})
	}
}
func (s *store) EdgesWithUnresolvedTarget() iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		s.read(func(r baseRows) error { return r.visitEdges([]byte{'U'}, yield) })
	}
}
func (s *store) DistinctExternalTargets(kinds []graph.EdgeKind, suffix string) []string {
	found := make(map[string]bool)
	s.read(func(r baseRows) error {
		seen := make(map[graph.EdgeKind]bool)
		for _, kind := range kinds {
			if kind == "" || seen[kind] {
				continue
			}
			seen[kind] = true
			id, err := r.dictID(string(kind))
			if err != nil {
				return err
			}
			if id == 0 {
				continue
			}
			if err = r.scan(numberKey('Z', id), func(key, v []byte) (bool, error) {
				fileID, err := keyWord(key, 1)
				if err != nil {
					return false, err
				}
				file, err := r.text(fileID)
				if err != nil {
					return false, err
				}
				if !strings.HasSuffix(file, suffix) {
					return true, nil
				}
				local, err := parseLocal(v)
				if err != nil {
					return false, err
				}
				target, err := r.endpoint(local)
				if err == nil {
					found[target] = true
				}
				return err == nil, err
			}); err != nil {
				return err
			}
		}
		return nil
	})
	out := make([]string, 0, len(found))
	for target := range found {
		out = append(out, target)
	}
	slices.Sort(out)
	return out
}
func (s *store) GetEdgeCandidates(endpoints []graph.EdgeEndpoint, sites []graph.EdgeSite) graph.EdgeCandidateSet {
	out := graph.NewEdgeCandidateSet()
	s.read(func(r baseRows) error {
		canonical := make(map[uint64]*graph.Edge)
		endpointSeen := make(map[uint64]bool)
		siteSeen := make(map[uint64]bool)
		collect := func(prefix []byte, seen map[uint64]bool, add func(*graph.Edge)) error {
			return r.scan(prefix, func(_, v []byte) (bool, error) {
				eid, err := parseLocal(v)
				if err != nil {
					return false, err
				}
				if seen[eid] {
					return true, nil
				}
				seen[eid] = true
				e := canonical[eid]
				if e == nil {
					e, err = r.edge(eid)
					if err != nil {
						return false, err
					}
					canonical[eid] = e
				}
				add(e)
				return true, nil
			})
		}
		for _, endpoint := range endpoints {
			if endpoint.From == "" || endpoint.To == "" {
				continue
			}
			from, err := r.local(logicalKey(endpoint.From))
			if err != nil {
				return err
			}
			to, err := r.local(logicalKey(endpoint.To))
			if err != nil {
				return err
			}
			if from == 0 || to == 0 {
				continue
			}
			if err = collect(numberKey('X', from, to), endpointSeen, out.AddEndpoint); err != nil {
				return err
			}
		}
		for _, site := range sites {
			if site.From == "" {
				continue
			}
			from, err := r.local(logicalKey(site.From))
			if err != nil {
				return err
			}
			if from == 0 {
				continue
			}
			prefix := numberKey('Y', from, uint64(site.Line))
			if site.Kind != "" {
				kind, err := r.dictID(string(site.Kind))
				if err != nil {
					return err
				}
				if kind == 0 {
					continue
				}
				prefix = numberKey('Y', from, uint64(site.Line), kind)
			}
			if err = collect(prefix, siteSeen, out.AddSite); err != nil {
				return err
			}
		}
		return nil
	})
	return out
}
