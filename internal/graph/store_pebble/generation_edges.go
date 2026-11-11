package store_pebble

import (
	"context"
	"math"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

func (r baseRows) endpointID(local uint64) (string, error) {
	if local&terminalBit != 0 {
		raw, err := r.get(numberKey('T', local))
		if err != nil {
			return "", err
		}
		if raw == nil {
			return "", invalid("missing terminal")
		}
		return string(raw), nil
	}
	raw, err := r.get(numberKey('N', local))
	if err != nil {
		return "", err
	}
	if raw == nil {
		return "", invalid("missing edge endpoint")
	}
	_, f, err := decodeFields(raw, 15, 3)
	if err != nil {
		return "", err
	}
	return f[0], nil
}
func (r baseRows) edgeSummary(eid uint64) (*graph.Edge, error) {
	raw, err := r.get(numberKey('E', eid))
	if err != nil {
		return nil, err
	}
	w, _, err := decodeFields(raw, 16, 1)
	if err != nil {
		return nil, err
	}
	if w[4] > 1 || w[5] > 1 || w[6] > 1 {
		return nil, invalid("edge boolean flag")
	}
	confidence := math.Float64frombits(w[3])
	if math.IsNaN(confidence) || math.IsInf(confidence, 0) {
		return nil, invalid("non-finite edge confidence")
	}
	from, err := r.endpointID(w[0])
	if err != nil {
		return nil, err
	}
	to, err := r.endpointID(w[1])
	if err != nil {
		return nil, err
	}
	values := make([]string, 5)
	for i := range values {
		values[i], err = r.text(w[7+i])
		if err != nil {
			return nil, err
		}
	}
	return &graph.Edge{From: from, To: to, Kind: graph.EdgeKind(values[0]), FilePath: values[1], Line: int(int64(w[2])), Confidence: confidence, ConfidenceLabel: values[2], Origin: values[3], Tier: values[4], CrossRepo: w[4] == 1}, nil
}
func (r baseRows) visitEdgeLocals(prefix []byte, visit func(uint64) (bool, error)) error {
	if len(prefix) == 0 {
		return nil
	}
	return r.scan(prefix, func(k, v []byte) (bool, error) {
		eid, err := parseLocal(v)
		if prefix[0] == 'E' {
			eid, err = keyWord(k, 0)
		}
		if err != nil {
			return false, err
		}
		return visit(eid)
	})
}
func (r baseRows) edgePrefix(prefix byte, id string) ([]byte, error) {
	local, err := r.local(logicalKey(id))
	if err != nil || local == 0 {
		return nil, err
	}
	return numberKey(prefix, local), nil
}
func (r baseRows) fileEdgePrefix(path string) ([]byte, error) {
	id, err := r.dictID(path)
	if err != nil || id == 0 {
		return nil, err
	}
	return numberKey('f', id), nil
}
func (s *store) EdgeEndpointsFrom(ids []string, kinds []graph.EdgeKind) []graph.EdgeEndpointRow {
	var out []graph.EdgeEndpointRow
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		allowed := map[graph.EdgeKind]bool{}
		for _, k := range kinds {
			if k != "" {
				allowed[k] = true
			}
		}
		if len(kinds) > 0 && len(allowed) == 0 {
			return nil
		}
		for _, id := range uniqueStrings(ids) {
			p, err := r.edgePrefix('O', id)
			if err != nil {
				return err
			}
			if err = r.visitEdgeLocals(p, func(eid uint64) (bool, error) {
				e, err := r.edgeSummary(eid)
				if err != nil {
					return false, err
				}
				if len(kinds) == 0 || allowed[e.Kind] {
					out = append(out, graph.EdgeEndpointRow{From: e.From, To: e.To, Kind: e.Kind, FilePath: e.FilePath})
				}
				return true, nil
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	return out
}
func (s *store) EdgeEndpointsRecordedAt(paths []string) []graph.EdgeEndpointRow {
	var out []graph.EdgeEndpointRow
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		for _, path := range uniqueStrings(paths) {
			p, err := r.fileEdgePrefix(path)
			if err != nil {
				return err
			}
			if err = r.visitEdgeLocals(p, func(eid uint64) (bool, error) {
				e, err := r.edgeSummary(eid)
				if err != nil {
					return false, err
				}
				out = append(out, graph.EdgeEndpointRow{From: e.From, To: e.To, Kind: e.Kind, FilePath: e.FilePath})
				return true, nil
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	return out
}
func (s *store) RecordedEdgesAt(paths []string) []*graph.Edge {
	var out []*graph.Edge
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		for _, path := range uniqueStrings(paths) {
			p, err := r.fileEdgePrefix(path)
			if err != nil {
				return err
			}
			if err = r.visitEdgeLocals(p, func(eid uint64) (bool, error) {
				e, err := r.edge(eid)
				if err == nil {
					out = append(out, e)
				}
				return err == nil, err
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	return out
}
func (s *store) GetOutEdgesByNodeIDsWithMetadataContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	return s.outgoingEvidence(ctx, ids, limit, nil)
}
func (s *store) ContractExtractionEdgesContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	return s.outgoingEvidence(ctx, ids, limit, []graph.EdgeKind{graph.EdgeCalls, graph.EdgeProvides, graph.EdgeConsumes})
}
func (s *store) outgoingEvidence(ctx context.Context, ids []string, limit int, kinds []graph.EdgeKind) (map[string][]*graph.Edge, bool, error) {
	ids = uniqueStrings(ids)
	out := map[string][]*graph.Edge{}
	total := 0
	truncated := false
	err := s.checkedRead(ctx, func(r baseRows) error {
		if len(ids) == 0 {
			return nil
		}
		if limit <= 0 {
			truncated = true
			return nil
		}
		for _, id := range ids {
			p, err := r.edgePrefix('O', id)
			if err != nil {
				return err
			}
			if err = r.visitEdgeLocals(p, func(eid uint64) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				summary, err := r.edgeSummary(eid)
				if err != nil {
					return false, err
				}
				if len(kinds) > 0 && !slices.Contains(kinds, summary.Kind) {
					return true, nil
				}
				if total == limit {
					truncated = true
					return false, nil
				}
				e, err := r.edge(eid)
				if err != nil {
					return false, err
				}
				out[e.From] = append(out[e.From], e)
				total++
				return true, nil
			}); err != nil {
				return err
			}
			if truncated {
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(out) == 0 {
		out = nil
	}
	return out, truncated, nil
}
func (s *store) RepoEdgesByKinds(repos []string, kinds []graph.EdgeKind) []graph.RepoEdgeRow {
	var out []graph.RepoEdgeRow
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		allowed := map[graph.EdgeKind]bool{}
		for _, k := range kinds {
			if k != "" {
				allowed[k] = true
			}
		}
		if len(allowed) == 0 {
			return nil
		}
		seen := map[string]bool{}
		for _, repo := range repos {
			if seen[repo] {
				continue
			}
			seen[repo] = true
			id, err := r.dictID(repo)
			if err != nil {
				return err
			}
			if id == 0 {
				continue
			}
			if err = r.visitEdgeLocals(numberKey('r', id), func(eid uint64) (bool, error) {
				e, err := r.edgeSummary(eid)
				if err != nil {
					return false, err
				}
				if !allowed[e.Kind] {
					return true, nil
				}
				e, err = r.edge(eid)
				if err != nil {
					return false, err
				}
				out = append(out, graph.RepoEdgeRow{RepoPrefix: repo, Edge: e})
				return true, nil
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	return out
}

type incomingSnapshotQuery struct {
	core *baseCore
	rows baseRows
}

func (q incomingSnapshotQuery) LookupIncomingSourceNode(ctx context.Context, reader graph.Reader, id string) (bool, bool, error) {
	peer, ok := reader.(*store)
	if !ok || peer.baseCore != q.core {
		return false, false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, true, err
	}
	local, err := q.rows.nodeLocal(id)
	return local != 0, true, err
}
func (s *store) IncomingSourceNodeExists(ctx context.Context, id string, query graph.IncomingSourceNodeQuery) (bool, error) {
	if ctx == nil {
		return false, invalid("incoming source context")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if query != nil {
		exists, handled, err := query.LookupIncomingSourceNode(ctx, s, id)
		if handled || err != nil {
			return exists, err
		}
	}
	exists := false
	err := s.checkedRead(ctx, func(r baseRows) error { local, err := r.nodeLocal(id); exists = local != 0; return err })
	return exists, err
}
func (r baseRows) incomingCandidate(key []byte) (graph.IncomingSourceCandidate, error) {
	from, err := keyWord(key, 2)
	if err != nil {
		return graph.IncomingSourceCandidate{}, err
	}
	file, err := keyWord(key, 3)
	if err != nil {
		return graph.IncomingSourceCandidate{}, err
	}
	id, err := r.endpointID(from)
	if err != nil {
		return graph.IncomingSourceCandidate{}, err
	}
	path, err := r.text(file)
	return graph.IncomingSourceCandidate{From: id, FilePath: path}, err
}
func (s *store) ReadIncomingSourceCandidates(ctx context.Context, targets []string, kind graph.EdgeKind) (map[string][]graph.IncomingSourceCandidate, error) {
	ids, err := graph.ValidateScopedIncomingSources(targets, 1)
	if err != nil {
		return nil, err
	}
	out := map[string][]graph.IncomingSourceCandidate{}
	count := 0
	err = s.checkedRead(ctx, func(r baseRows) error {
		for _, target := range ids {
			p, err := r.incomingPrefix(target, kind)
			if err != nil {
				return err
			}
			if p == nil {
				continue
			}
			if err = r.scan(p, func(key, _ []byte) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				count++
				if count > graph.MaxIncomingSourceCandidateRows {
					return false, &graph.BoundedLocalizationLimitError{Resource: "incoming-source candidate inspections", Limit: graph.MaxIncomingSourceCandidateRows}
				}
				c, err := r.incomingCandidate(key)
				if err == nil && c.From != "" {
					out[target] = append(out[target], c)
				}
				return err == nil, err
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (r baseRows) incomingPrefix(target string, kind graph.EdgeKind) ([]byte, error) {
	p, err := r.edgePrefix('I', target)
	if err != nil || p == nil {
		return nil, err
	}
	k, err := r.dictID(string(kind))
	if err != nil || k == 0 {
		return nil, err
	}
	return append(p, localBytes(k)...), nil
}
func (s *store) FindIncomingSourcesScoped(ctx context.Context, targets []string, kind graph.EdgeKind, limit int, scope graph.IncomingSourceScope, budget *graph.IncomingSourceBudget) (graph.BoundedIncomingSourceProjection, error) {
	ids, err := graph.ValidateScopedIncomingSources(targets, limit)
	if err != nil {
		return graph.BoundedIncomingSourceProjection{}, err
	}
	if budget == nil {
		budget = &graph.IncomingSourceBudget{}
	}
	out := graph.BoundedIncomingSourceProjection{Sources: map[string][]string{}, Truncated: map[string]bool{}}
	err = s.checkedRead(ctx, func(r baseRows) error {
		if limit <= 0 {
			for _, id := range ids {
				out.Truncated[id] = true
			}
			return nil
		}
		filter := scope.NewFilter()
		query := incomingSnapshotQuery{s.baseCore, r}
		for _, target := range ids {
			visible, err := filter.TargetVisible(ctx, target, query)
			if err != nil {
				return err
			}
			if !visible {
				continue
			}
			prefix, err := r.incomingPrefix(target, kind)
			if err != nil {
				return err
			}
			if prefix == nil {
				continue
			}
			lower := prefix
			upper := prefixEnd(prefix)
			seen := map[string]bool{}
			for {
				var page []graph.IncomingSourceCandidate
				var last []byte
				capRows := min(128, budget.Remaining()+1)
				err = r.scanRange(lower, upper, func(key, _ []byte) (bool, error) {
					if err := ctx.Err(); err != nil {
						return false, err
					}
					c, err := r.incomingCandidate(key)
					if err != nil {
						return false, err
					}
					page = append(page, c)
					last = append(last[:0], key...)
					return len(page) < capRows, nil
				})
				if err != nil {
					return err
				}
				if err = budget.Charge(len(page)); err != nil {
					return err
				}
				for _, c := range page {
					allowed, err := filter.Allows(ctx, c, query)
					if err != nil {
						return err
					}
					if !allowed {
						continue
					}
					seen[c.From] = true
					if len(seen) > limit {
						out.Truncated[target] = true
						break
					}
				}
				if out.Truncated[target] || len(page) < capRows {
					break
				}
				lower = append(last, 0)
			}
			if !out.Truncated[target] {
				for id := range seen {
					out.Sources[target] = append(out.Sources[target], id)
				}
				slices.Sort(out.Sources[target])
			}
		}
		return nil
	})
	if err != nil {
		return graph.BoundedIncomingSourceProjection{}, err
	}
	return out, nil
}

var _ graph.ScopedIncomingSourceReader = (*store)(nil)
var _ graph.BoundedIncomingSourceCandidateReader = (*store)(nil)
var _ graph.IncomingSourceNodeChecker = (*store)(nil)
var _ graph.EdgeEndpointReader = (*store)(nil)

func (s *store) NodeNamesByIDs(ids []string) map[string]string {
	out := map[string]string{}
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		for _, id := range uniqueStrings(ids) {
			local, err := r.nodeLocal(id)
			if err != nil {
				return err
			}
			if local == 0 {
				continue
			}
			n, err := r.nodeSummary(local)
			if err != nil {
				return err
			}
			out[id] = n.Name
		}
		return nil
	}))
	return out
}
func (s *store) OutEdgePathsFrom(ids []string) map[string][]string {
	out := map[string][]string{}
	for _, row := range s.EdgeEndpointsFrom(ids, nil) {
		out[row.From] = append(out[row.From], row.FilePath)
	}
	for id, paths := range out {
		slices.Sort(paths)
		out[id] = slices.Compact(paths)
	}
	return out
}

func validateRecordedEdgeIndex(ctx context.Context, r baseRows, edges uint64) error {
	count := uint64(0)
	err := r.visitEdgeLocals([]byte{'E'}, func(eid uint64) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		e, err := r.edgeSummary(eid)
		if err != nil {
			return false, err
		}
		file, err := r.dictID(e.FilePath)
		if err != nil {
			return false, err
		}
		mapped, err := r.local(numberKey('f', file, eid))
		if err != nil {
			return false, err
		}
		if mapped != eid {
			return false, invalid("recorded-file edge index mismatch")
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	err = r.scan([]byte{'f'}, func(key, value []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if len(key) != 17 {
			return false, invalid("recorded-file edge index key")
		}
		eid, err := keyWord(key, 1)
		if err != nil {
			return false, err
		}
		mapped, err := parseLocal(value)
		if err != nil {
			return false, err
		}
		if mapped != eid {
			return false, invalid("recorded-file edge index reference")
		}
		count++
		return true, nil
	})
	if err != nil {
		return err
	}
	if count != edges {
		return invalid("recorded-file edge index count")
	}
	return nil
}
