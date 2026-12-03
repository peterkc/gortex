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

func (s *Snapshot) ScopedOutlineCountsFiltered(scope graph.NodeScope, filter graph.OutlineEdgeFilter) (graph.OutlineCounts, error) {
	out := graph.OutlineCounts{ByLanguage: make(map[string]int)}
	type outlineNode struct {
		kind graph.NodeKind
		path string
	}
	allowed := make(map[string]outlineNode)
	admit := func(n *graph.Node) bool {
		if scope.Allows(n) {
			allowed[n.ID] = outlineNode{kind: n.Kind, path: n.FilePath}
			out.TotalNodes++
			if n.Language != "" {
				out.ByLanguage[n.Language]++
			}
		}
		return true
	}
	if len(scope.RepoAllow) == 0 {
		decodeRows(s, []byte{familyNode}, decodeNodeLight, admit)
	} else {
		// NodeScope admits unowned nodes even with a repository narrow.
		repos := []string{""}
		for repo, ok := range scope.RepoAllow {
			if repo != "" && ok {
				repos = append(repos, repo)
			}
		}
		s.NodesLightInScopeSeq(repos, nil)(admit)
	}
	if err := s.ReadError(); err != nil {
		return graph.OutlineCounts{}, err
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
		decodeRows(s, keyStrings([]byte{familyEdge, edgeOut}, id), decode, func(e *graph.Edge) bool {
			if to, ok := allowed[e.To]; ok && filter.Allows(e, &node, &graph.Node{Kind: to.kind}) {
				out.TotalEdges++
			}
			return true
		})
		// Imports are scoped at the target, including imports from outside
		// the selected repositories. The incoming kind key bounds that read.
		if !slices.Contains(filter.ExcludeKinds, graph.EdgeImports) {
			prefix := keyStrings([]byte{familyEdge, edgeIn}, id, string(graph.EdgeImports))
			decodeRows(s, prefix, decode, func(e *graph.Edge) bool {
				var from *graph.Node
				if source, ok := allowed[e.From]; ok {
					from = &graph.Node{Kind: source.kind}
				} else if len(filter.ExcludeNodeKinds) != 0 {
					var ok bool
					if from, ok = outsideSources[e.From]; !ok {
						from = s.lightNode(e.From)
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
				return true
			})
		}
		if err := s.ReadError(); err != nil {
			return graph.OutlineCounts{}, err
		}
	}
	for path, count := range imports {
		out.FileImports = append(out.FileImports, graph.FileImportCountRow{FilePath: path, Count: count})
	}
	return out, nil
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
