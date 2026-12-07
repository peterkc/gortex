package store_pebble

import (
	"context"
	"iter"
	"maps"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.ScopedOutlineAggregator         = (*Snapshot)(nil)
	_ graph.FilteredScopedOutlineAggregator = (*Snapshot)(nil)
	_ graph.ScopedDeadCodeReader            = (*Snapshot)(nil)
	_ graph.FilteredScopedDeadCodeReader    = (*Snapshot)(nil)
	_ graph.FileEditingContext              = (*Snapshot)(nil)
)

func (s *Snapshot) FileEditingContext(path string, kinds []graph.NodeKind) *graph.FileEditingContextResult {
	if err := s.requireNodeGroups(kinds...); err != nil {
		s.retain(err)
		return nil
	}
	return graph.FileEditingContextOf(s, path, kinds)
}

func (s *Snapshot) ScopedOutlineCounts(scope graph.NodeScope) (graph.OutlineCounts, error) {
	return s.ScopedOutlineCountsFiltered(scope, graph.OutlineEdgeFilter{})
}

// StagedOutline is the node summary and the relation sections a caller requested.
type StagedOutline struct {
	graph.OutlineCounts
	Files int
	Mains []*graph.Node
}

// StagedOutlineCounts reads only the requested sections. The caller must check
// the matching stages and relation coverage on this snapshot first.
func (s *Snapshot) StagedOutlineCounts(ctx context.Context, scope graph.NodeScope, withImports, withEdges bool) (StagedOutline, error) {
	return s.scopedOutlineCounts(ctx, scope, graph.OutlineEdgeFilter{}, withImports, withEdges)
}

func (s *Snapshot) ScopedOutlineCountsFiltered(scope graph.NodeScope, filter graph.OutlineEdgeFilter) (graph.OutlineCounts, error) {
	out, err := s.scopedOutlineCounts(context.Background(), scope, filter, true, true)
	s.retain(err)
	return out.OutlineCounts, err
}

func (s *Snapshot) scopedOutlineCounts(ctx context.Context, scope graph.NodeScope, filter graph.OutlineEdgeFilter, withImports, withEdges bool) (StagedOutline, error) {
	out := StagedOutline{OutlineCounts: graph.OutlineCounts{ByLanguage: make(map[string]int)}}
	type outlineNode struct {
		kind graph.NodeKind
		path string
	}
	allowed := make(map[string]outlineNode)
	admit := func(n *graph.Node) (bool, error) {
		if scope.Allows(n) {
			if withImports || withEdges {
				allowed[n.ID] = outlineNode{kind: n.Kind, path: n.FilePath}
			}
			out.TotalNodes++
			if n.Language != "" {
				out.ByLanguage[n.Language]++
			}
			if n.Kind == graph.KindFile {
				out.Files++
			}
			if n.Name == "main" && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
				out.Mains = append(out.Mains, n)
			}
		}
		return true, nil
	}
	if len(scope.RepoAllow) == 0 {
		if err := scan(ctx, s, []byte{familyNode}, func(_, raw []byte) (bool, error) {
			n, err := decodeNodeLight(raw)
			if err != nil {
				return false, err
			}
			return admit(n)
		}); err != nil {
			return StagedOutline{}, err
		}
	} else {
		// NodeScope admits unowned nodes even with a repository narrow.
		repos := []string{""}
		for repo, ok := range scope.RepoAllow {
			if repo != "" && ok {
				repos = append(repos, repo)
			}
		}
		slices.Sort(repos)
		for _, repo := range repos {
			if err := s.scanIndexedNodes(ctx, keyStrings([]byte{familyRepo}, repo), decodeNodeLight, admit); err != nil {
				return StagedOutline{}, err
			}
		}
	}
	if err := s.ReadError(); err != nil {
		return StagedOutline{}, err
	}
	imports := make(map[string]int)
	decode := decodeEdgeLight
	if filter.ExcludeVia != "" {
		decode = decodeEdge
	}
	outsideSources := make(map[string]*graph.Node)
	for _, id := range slices.Sorted(maps.Keys(allowed)) {
		n := allowed[id]
		node := graph.Node{Kind: n.kind}
		if withEdges {
			prefix := keyStrings([]byte{familyEdge, edgeOut}, id)
			if err := scan(ctx, s, prefix, func(_, raw []byte) (bool, error) {
				e, err := decode(raw)
				if err != nil {
					return false, err
				}
				if to, ok := allowed[e.To]; ok && filter.Allows(e, &node, &graph.Node{Kind: to.kind}) {
					out.TotalEdges++
				}
				return true, nil
			}); err != nil {
				return StagedOutline{}, err
			}
		}
		// Imports are scoped at the target, including imports from outside
		// the selected repositories. The incoming kind key bounds that read.
		if withImports && !slices.Contains(filter.ExcludeKinds, graph.EdgeImports) {
			prefix := keyStrings([]byte{familyEdge, edgeIn}, id, string(graph.EdgeImports))
			if err := scan(ctx, s, prefix, func(_, raw []byte) (bool, error) {
				e, err := decode(raw)
				if err != nil {
					return false, err
				}
				var from *graph.Node
				if source, ok := allowed[e.From]; ok {
					from = &graph.Node{Kind: source.kind}
				} else if len(filter.ExcludeNodeKinds) != 0 {
					var ok bool
					if from, ok = outsideSources[e.From]; !ok {
						from, err = point(s, keyStrings([]byte{familyNode}, e.From), decodeNodeLight)
						if err != nil {
							return false, err
						}
						outsideSources[e.From] = from
					}
				}
				if filter.Allows(e, from, &node) {
					path := n.path
					if path == "" {
						path = id
					}
					imports[path]++
				}
				return true, nil
			}); err != nil {
				return StagedOutline{}, err
			}
		}
	}
	for path, count := range imports {
		out.FileImports = append(out.FileImports, graph.FileImportCountRow{FilePath: path, Count: count})
	}
	return out, ctx.Err()
}

func (s *Snapshot) NodesByKindInRepos(kind graph.NodeKind, repos []string) iter.Seq[*graph.Node] {
	if repos == nil {
		return s.NodesByKind(kind)
	}
	return func(yield func(*graph.Node) bool) {
		if err := s.requireNodeGroups(kind); err != nil {
			s.retain(err)
			return
		}
		seen := make(map[string]bool, len(repos))
		for _, repo := range repos {
			if seen[repo] {
				continue
			}
			seen[repo] = true
			if !s.mergeScopedNodes([][]byte{keyStrings([]byte{familyRepo}, repo)}, kind, decodeNode, func(n *graph.Node) bool {
				return n.Kind != kind || yield(n)
			}) {
				return
			}
		}
	}
}

func (s *Snapshot) DeadCodeCandidatesInRepos(kinds []graph.NodeKind, incoming map[graph.NodeKind][]graph.EdgeKind, repos []string) []*graph.Node {
	out, _ := s.DeadCodeCandidatesInReposFiltered(kinds, incoming, repos, graph.OutlineEdgeFilter{})
	return out
}

func (s *Snapshot) DeadCodeCandidatesInReposFiltered(kinds []graph.NodeKind, incoming map[graph.NodeKind][]graph.EdgeKind, repos []string, filter graph.OutlineEdgeFilter) ([]*graph.Node, error) {
	var out []*graph.Node
	for kind := range uniqueNonempty(kinds) {
		useKinds := slices.Collect(uniqueNonempty(incoming[kind]))
		if err := s.requireDeadCodeGroups(kind, useKinds); err != nil {
			s.retain(err)
			return nil, err
		}
		for n := range s.NodesByKindInRepos(kind, repos) {
			used := false
			prefix := keyStrings([]byte{familyEdge, edgeIn}, n.ID)
			err := scan(context.Background(), s, prefix, func(_, raw []byte) (bool, error) {
				e, err := decodeEdge(raw)
				if err != nil {
					return false, err
				}
				if len(useKinds) != 0 && !slices.Contains(useKinds, e.Kind) {
					return true, nil
				}
				used = !graph.IsOwnBindingMemberOf(e, n) && filter.Allows(e, s.lightNode(e.From), n)
				return !used, nil
			})
			if err != nil {
				s.retain(err)
				return nil, err
			}
			if !used {
				out = append(out, n)
			}
		}
	}
	return out, s.ReadError()
}

func (s *Snapshot) IfaceImplementsRowsInRepos(repos []string) []graph.IfaceImplementsRow {
	out, _ := s.IfaceImplementsRowsInReposFiltered(repos, graph.OutlineEdgeFilter{})
	return out
}

func (s *Snapshot) IfaceImplementsRowsInReposFiltered(repos []string, filter graph.OutlineEdgeFilter) ([]graph.IfaceImplementsRow, error) {
	if repos != nil && len(repos) == 0 {
		return nil, nil
	}
	var out []graph.IfaceImplementsRow
	for e := range s.EdgesByKind(graph.EdgeImplements) {
		from := s.lightNode(e.From)
		if repos != nil && (from == nil || !slices.Contains(repos, from.RepoPrefix)) {
			continue
		}
		iface := s.GetNode(e.To)
		if iface == nil || iface.Kind != graph.KindInterface || !filter.Allows(e, from, iface) {
			continue
		}
		if _, ok := iface.Meta["methods"]; ok {
			out = append(out, graph.IfaceImplementsRow{TypeID: e.From, IfaceID: iface.ID, IfaceMeta: iface.Meta})
		}
	}
	return out, s.ReadError()
}
