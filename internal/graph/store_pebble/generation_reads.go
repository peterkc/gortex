package store_pebble

import (
	"context"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Projected reads use the fixed header, never the opaque metadata decoder.
func (r baseRows) nodeSummary(local uint64) (*graph.Node, error) {
	raw, err := r.get(numberKey('N', local))
	if err != nil || raw == nil {
		return nil, err
	}
	w, f, err := decodeFields(raw, 15, 3)
	if err != nil {
		return nil, err
	}
	if w[4] > 1 {
		return nil, invalid("node stub flag")
	}
	values := make([]string, 8)
	for i := range values {
		values[i], err = r.text(w[5+i])
		if err != nil {
			return nil, err
		}
	}
	return &graph.Node{ID: f[0], Kind: graph.NodeKind(values[0]), Name: values[1], QualName: values[2], FilePath: values[3], Language: values[4], RepoPrefix: values[5], WorkspaceID: values[6], ProjectID: values[7], StartLine: int(int64(w[0])), EndLine: int(int64(w[1])), StartColumn: int(int64(w[2])), EndColumn: int(int64(w[3]))}, nil
}
func (r baseRows) nodeLocal(id string) (uint64, error) {
	local, err := r.local(logicalKey(id))
	if local&terminalBit != 0 {
		local = 0
	}
	return local, err
}
func (r baseRows) nodeByID(id string) (*graph.Node, error) {
	local, err := r.nodeLocal(id)
	if err != nil || local == 0 {
		return nil, err
	}
	return r.node(local)
}
func (s *store) checkedRead(ctx context.Context, visit func(baseRows) error) error {
	if s == nil || s.baseCore == nil {
		return invalid("read needs a native generation")
	}
	return s.readContext(ctx, visit)
}
func (r baseRows) nodePrefix(prefix byte, values ...string) ([]byte, error) {
	ids := make([]uint64, len(values))
	for i, v := range values {
		id, err := r.dictID(v)
		if err != nil || id == 0 {
			return nil, err
		}
		ids[i] = id
	}
	return numberKey(prefix, ids...), nil
}
func (r baseRows) visitNodeLocals(prefix []byte, visit func(uint64) (bool, error)) error {
	if len(prefix) == 0 {
		return nil
	}
	return r.scan(prefix, func(k, v []byte) (bool, error) {
		local, err := parseLocal(v)
		if prefix[0] == 'N' {
			local, err = keyWord(k, 0)
		}
		if err != nil {
			return false, err
		}
		return visit(local)
	})
}

// Sorting only selected references preserves logical-ID order and iterator stop.
func (r baseRows) orderedNodeLocals(prefix []byte) ([]uint64, error) {
	type ref struct {
		local uint64
		id    string
	}
	var refs []ref
	err := r.visitNodeLocals(prefix, func(local uint64) (bool, error) {
		n, err := r.nodeSummary(local)
		if err != nil {
			return false, err
		}
		if n == nil {
			return false, invalid("missing indexed node")
		}
		refs = append(refs, ref{local, n.ID})
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(refs, func(a, b ref) int { return strings.Compare(a.id, b.id) })
	out := make([]uint64, len(refs))
	for i, ref := range refs {
		out[i] = ref.local
	}
	return out, nil
}
func (s *store) VisitNodesByNameContext(ctx context.Context, name string, yield func(*graph.Node) bool) error {
	return s.VisitNodesByNamesContext(ctx, []string{name}, yield)
}
func (s *store) VisitNodesByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	return s.visitNamedNodes(ctx, names, nil, false, yield)
}
func (s *store) VisitNodeDeclarationsByNamesContext(ctx context.Context, names []string, yield func(*graph.Node) bool) error {
	return s.visitNamedNodes(ctx, names, nil, true, yield)
}
func (s *store) VisitNodeDeclarationsByNamesInRepoContext(ctx context.Context, names []string, repo string, yield func(*graph.Node) bool) error {
	return s.visitNamedNodes(ctx, names, &repo, true, yield)
}
func (s *store) visitNamedNodes(ctx context.Context, names []string, repo *string, declarations bool, yield func(*graph.Node) bool) error {
	return s.checkedRead(ctx, func(r baseRows) error {
		if yield == nil {
			return nil
		}
		seen := map[string]bool{}
		for _, name := range names {
			if seen[name] {
				continue
			}
			seen[name] = true
			prefix, err := r.nodePrefix('A', name)
			if repo != nil {
				prefix, err = r.nodePrefix('J', name, *repo)
			}
			if err != nil {
				return err
			}
			locals, err := r.orderedNodeLocals(prefix)
			if err != nil {
				return err
			}
			for _, local := range locals {
				if err := ctx.Err(); err != nil {
					return err
				}
				var n *graph.Node
				if declarations {
					n, err = r.nodeSummary(local)
					if err == nil {
						n = &graph.Node{ID: n.ID, Name: n.Name, Kind: n.Kind, FilePath: n.FilePath, RepoPrefix: n.RepoPrefix}
					}
				} else {
					n, err = r.node(local)
				}
				if err != nil {
					return err
				}
				if !yield(n) {
					return ctx.Err()
				}
			}
		}
		return nil
	})
}
func (s *store) FindNodesByNameContext(ctx context.Context, name string) ([]*graph.Node, error) {
	var out []*graph.Node
	err := s.VisitNodesByNameContext(ctx, name, func(n *graph.Node) bool { out = append(out, n); return true })
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) VisitNodesByNameContainingFolded(substr string, yield func(*graph.Node) bool) {
	s.must(s.VisitNodesByNameContainingFoldedContext(context.Background(), substr, yield))
}
func (s *store) VisitNodesByNameContainingFoldedContext(ctx context.Context, substr string, yield func(*graph.Node) bool) error {
	return s.checkedRead(ctx, func(r baseRows) error {
		if substr == "" || yield == nil {
			return nil
		}
		needle := strings.ToLower(substr)
		// L is already logical-ID ordered; filter its fixed header before hydration.
		return r.visitNodeLocals([]byte{'L'}, func(local uint64) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if local&terminalBit != 0 {
				return true, nil
			}
			n, err := r.nodeSummary(local)
			if err != nil {
				return false, err
			}
			if n == nil {
				return false, invalid("missing logical node")
			}
			if n.Name == "" || !strings.Contains(strings.ToLower(n.Name), needle) {
				return true, nil
			}
			n, err = r.node(local)
			if err != nil {
				return false, err
			}
			return yield(n), ctx.Err()
		})
	})
}
func (s *store) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	out := map[string]*graph.Node{}
	err := s.checkedRead(ctx, func(r baseRows) error {
		for _, id := range uniqueStrings(ids) {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := r.nodeByID(id)
			if err != nil {
				return err
			}
			if n != nil {
				out[id] = n
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) nodePresenceByIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	err := s.checkedRead(ctx, func(r baseRows) error {
		for _, id := range uniqueStrings(ids) {
			if err := ctx.Err(); err != nil {
				return err
			}
			local, err := r.nodeLocal(id)
			if err != nil {
				return err
			}
			if local != 0 {
				out[id] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) nodeKindsByIDs(ctx context.Context, ids []string) (map[string]graph.NodeKindRow, error) {
	out := map[string]graph.NodeKindRow{}
	err := s.checkedRead(ctx, func(r baseRows) error {
		for _, id := range uniqueStrings(ids) {
			if err := ctx.Err(); err != nil {
				return err
			}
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
			if n == nil {
				return invalid("missing logical node")
			}
			out[id] = graph.NodeKindRow{Kind: n.Kind, FilePath: n.FilePath, RepoPrefix: n.RepoPrefix}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func uniqueStrings(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range in {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
func (s *store) NodesByKindsContext(ctx context.Context, kinds []graph.NodeKind) ([]*graph.Node, error) {
	var out []*graph.Node
	err := s.checkedRead(ctx, func(r baseRows) error {
		seen := map[graph.NodeKind]bool{}
		for _, kind := range kinds {
			if kind == "" || seen[kind] {
				continue
			}
			seen[kind] = true
			p, err := r.nodePrefix('K', string(kind))
			if err != nil {
				return err
			}
			if err = r.visitNodeLocals(p, func(local uint64) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				n, err := r.node(local)
				if err == nil {
					out = append(out, n)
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
	slices.SortFunc(out, func(a, b *graph.Node) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}
func (s *store) FindNodesByNamesInRepoLanguages(names []string, repo string, languages []string) map[string][]*graph.Node {
	out := map[string][]*graph.Node{}
	s.must(s.checkedRead(context.Background(), func(r baseRows) error {
		allowed := map[string]bool{}
		for _, lang := range languages {
			allowed[lang] = true
		}
		for _, name := range uniqueStrings(names) {
			p, err := r.nodePrefix('J', name, repo)
			if err != nil {
				return err
			}
			locals, err := r.orderedNodeLocals(p)
			if err != nil {
				return err
			}
			for _, local := range locals {
				n, err := r.nodeSummary(local)
				if err != nil {
					return err
				}
				if len(languages) > 0 && !allowed[n.Language] {
					continue
				}
				n, err = r.node(local)
				if err != nil {
					return err
				}
				out[name] = append(out[name], n)
			}
		}
		return nil
	}))
	return out
}
func (s *store) NodeIDsByKindsBoundedContext(ctx context.Context, kinds []graph.NodeKind, limit int) ([]string, bool, error) {
	var out []string
	complete := limit > 0
	err := s.checkedRead(ctx, func(r baseRows) error {
		if limit <= 0 {
			return nil
		}
		seen := map[graph.NodeKind]bool{}
		for _, kind := range kinds {
			if seen[kind] {
				continue
			}
			seen[kind] = true
			p, err := r.nodePrefix('K', string(kind))
			if err != nil {
				return err
			}
			err = r.visitNodeLocals(p, func(local uint64) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				if len(out) == limit {
					complete = false
					return false, nil
				}
				raw, err := r.get(numberKey('N', local))
				if err != nil {
					return false, err
				}
				_, f, err := decodeFields(raw, 15, 3)
				if err == nil {
					out = append(out, f[0])
				}
				return err == nil, err
			})
			if err != nil {
				return err
			}
			if !complete {
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if !complete {
		return nil, false, nil
	}
	slices.Sort(out)
	return out, true, nil
}
func (s *store) ContractAnalysisNodesContext(ctx context.Context, limit int) ([]*graph.Node, bool, error) {
	if limit <= 0 || limit > 65536 {
		return nil, false, invalid("contract analysis node limit")
	}
	var out []*graph.Node
	truncated := false
	err := s.checkedRead(ctx, func(r baseRows) error {
		return r.visitNodeLocals([]byte{'L'}, func(local uint64) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if local&terminalBit != 0 {
				return true, nil
			}
			if len(out) == limit {
				truncated = true
				return false, nil
			}
			n, err := r.node(local)
			if err == nil {
				out = append(out, n)
			}
			return err == nil, err
		})
	})
	if err != nil {
		return nil, false, err
	}
	return out, truncated, nil
}
func (s *store) GenerationPayloadPresence() (nodes, edges bool) {
	err := s.checkedRead(context.Background(), func(r baseRows) error {
		n, err := r.local([]byte{'g', 'n'})
		if err != nil {
			return err
		}
		e, err := r.local([]byte{'g', 'e'})
		nodes, edges = n > 0, e > 0
		return err
	})
	if err != nil {
		return true, true
	}
	return
}
func (s *store) NodeIdentityLocalizationSummariesContext(ctx context.Context, ids []string, includeTestFlag bool) ([]*graph.Node, error) {
	if s == nil || s.generation == nil || s.ViewGeneration() <= 0 {
		return nil, storage.ErrGenerationMaskInvalidValue
	}
	if len(ids) > 256 {
		return nil, &graph.BoundedLocalizationLimitError{Resource: "carried localization identities", Limit: 256}
	}
	var out []*graph.Node
	err := s.checkedRead(ctx, func(r baseRows) error {
		ordered := slices.Clone(ids)
		slices.Sort(ordered)
		ordered = slices.Compact(ordered)
		for _, id := range ordered {
			if id == "" {
				return storage.ErrGenerationMaskIntegrity
			}
			local, err := r.nodeLocal(id)
			if err != nil {
				return err
			}
			if local == 0 {
				return storage.ErrGenerationMaskIntegrity
			}
			n, err := r.nodeSummary(local)
			if err != nil {
				return err
			}
			if includeTestFlag {
				full, err := r.node(local)
				if err != nil {
					return err
				}
				if test, ok := full.Meta["is_test"]; ok {
					n.Meta = map[string]any{"is_test": test}
				}
			}
			out = append(out, n)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) NodeIdentityMaskSummariesContext(ctx context.Context, masks []storage.NodeIdentityMask) ([]*graph.Node, error) {
	var out []*graph.Node
	err := s.checkedRead(ctx, func(r baseRows) error {
		seen := map[string]storage.NodeIdentityMaskKind{}
		for _, m := range masks {
			if m.NodeID == "" || (m.Kind != storage.NodeIdentityMaskLegacy && m.Kind != storage.NodeIdentityMaskReplace) {
				return storage.ErrGenerationMaskInvalidValue
			}
			if k, ok := seen[m.NodeID]; ok && k != m.Kind {
				return storage.ErrGenerationMaskInvalidValue
			}
			seen[m.NodeID] = m.Kind
		}
		ids := make([]string, 0, len(seen))
		for id := range seen {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			local, err := r.nodeLocal(id)
			if err != nil {
				return err
			}
			if local == 0 {
				if seen[id] == storage.NodeIdentityMaskReplace {
					return storage.ErrGenerationMaskIntegrity
				}
				continue
			}
			n, err := r.nodeSummary(local)
			if err != nil {
				return err
			}
			out = append(out, n)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Full bases admit no mask writers. Empty physical mask sets are authoritative.
func (s *store) FileMasks() ([]storage.FileMask, error) {
	return s.FileMasksContext(context.Background())
}
func (s *store) FileMasksContext(ctx context.Context) ([]storage.FileMask, error) {
	err := s.checkedRead(ctx, func(baseRows) error { return nil })
	return nil, err
}
func (s *store) FileMasksForContext(ctx context.Context, _ string, _ []string) ([]storage.FileMask, error) {
	return s.FileMasksContext(ctx)
}
func (s *store) EdgeSourceMasksContext(ctx context.Context) ([]storage.EdgeSourceMask, error) {
	err := s.checkedRead(ctx, func(baseRows) error { return nil })
	return nil, err
}
func (s *store) NodeIdentityMasksContext(ctx context.Context) ([]storage.NodeIdentityMask, error) {
	err := s.checkedRead(ctx, func(baseRows) error { return nil })
	return nil, err
}

func (s *store) NodesInScopeSeq(repos, paths []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	return s.scopedNodes(repos, paths, kinds, false)
}
func (s *store) NodesLightInScopeSeq(repos, paths []string) iter.Seq[*graph.Node] {
	return s.scopedNodes(repos, paths, nil, true)
}
func (s *store) NodesLightByKindsInScopeSeq(repos, paths []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	return s.scopedNodes(repos, paths, kinds, true)
}
func (s *store) scopedNodes(repos, paths []string, kinds []graph.NodeKind, summary bool) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		s.must(s.checkedRead(context.Background(), func(r baseRows) error {
			repos, paths = slices.Compact(slices.Sorted(slices.Values(repos))), slices.Compact(slices.Sorted(slices.Values(paths)))
			if len(repos) == 0 && len(paths) == 0 {
				return nil
			}
			repoSet := map[string]bool{}
			for _, repo := range repos {
				repoSet[repo] = true
			}
			fileSet := map[string]bool{}
			for _, path := range paths {
				fileSet[path] = true
			}
			var candidates []uint64
			seen := map[uint64]bool{}
			keys := repos
			prefix := byte('R')
			if len(paths) > 0 {
				keys = paths
				prefix = 'P'
			}
			for _, key := range keys {
				p, err := r.nodePrefix(prefix, key)
				if err != nil {
					return err
				}
				if err = r.visitNodeLocals(p, func(local uint64) (bool, error) {
					if !seen[local] {
						seen[local] = true
						candidates = append(candidates, local)
					}
					return true, nil
				}); err != nil {
					return err
				}
			}
			summaries := map[uint64]*graph.Node{}
			for _, local := range candidates {
				n, err := r.nodeSummary(local)
				if err != nil {
					return err
				}
				if n == nil {
					return invalid("missing scoped node")
				}
				summaries[local] = n
			}
			slices.SortFunc(candidates, func(a, b uint64) int { return strings.Compare(summaries[a].ID, summaries[b].ID) })
			wanted := kinds
			if len(wanted) == 0 {
				wanted = []graph.NodeKind{""}
			}
			seenKinds := map[graph.NodeKind]bool{}
			for _, kind := range wanted {
				if seenKinds[kind] || (kind == "" && len(kinds) > 0) {
					continue
				}
				seenKinds[kind] = true
				for _, local := range candidates {
					n := summaries[local]
					if len(repoSet) > 0 && !repoSet[n.RepoPrefix] || len(fileSet) > 0 && !fileSet[n.FilePath] || kind != "" && n.Kind != kind {
						continue
					}
					if !summary {
						var err error
						n, err = r.node(local)
						if err != nil {
							return err
						}
					}
					if !yield(n) {
						return nil
					}
				}
			}
			return nil
		}))
	}
}

var _ graph.NodeKindsByIDsReader = (*store)(nil)
var _ graph.NodePresenceByIDsReader = (*store)(nil)
var _ graph.FileEditingContextReadScope = (*store)(nil)

func (s *store) GetNodePresenceByIDsContext(ctx context.Context, ids []string) (out map[string]struct{}, err error) {
	observe := graph.NodeKindReadObserver(ctx)
	if observe == nil {
		return s.nodePresenceByIDs(ctx, ids)
	}
	started := time.Now()
	defer func() {
		sample := graph.NodeKindReadTiming{Batches: 1, InputIDs: len(uniqueStrings(ids)), Rows: len(out), Total: time.Since(started)}
		if err != nil {
			sample.Errors = 1
		}
		observe(sample)
	}()
	return s.nodePresenceByIDs(ctx, ids)
}
func (s *store) GetNodeKindsByIDsContext(ctx context.Context, ids []string) (out map[string]graph.NodeKindRow, err error) {
	observe := graph.NodeKindReadObserver(ctx)
	if observe == nil {
		return s.nodeKindsByIDs(ctx, ids)
	}
	started := time.Now()
	defer func() {
		sample := graph.NodeKindReadTiming{Batches: 1, InputIDs: len(uniqueStrings(ids)), Rows: len(out), Total: time.Since(started)}
		if err != nil {
			sample.Errors = 1
		}
		observe(sample)
	}()
	return s.nodeKindsByIDs(ctx, ids)
}
