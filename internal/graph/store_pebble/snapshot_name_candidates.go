package store_pebble

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.BoundedExactNameReader       = (*Snapshot)(nil)
	_ graph.BoundedFileNodeReader        = (*Snapshot)(nil)
	_ graph.FilteredContainingNameReader = (*Snapshot)(nil)
	_ graph.FoldedNameCandidateReader    = (*Snapshot)(nil)
)

func (s *Snapshot) scanIndexedNodes(ctx context.Context, prefix []byte, decode decodeRow[*graph.Node], yield func(*graph.Node) (bool, error)) error {
	return scan(ctx, s, prefix, func(_, raw []byte) (bool, error) {
		n, err := point(s, keyStrings([]byte{familyNode}, string(raw)), decode)
		if err != nil {
			return false, err
		}
		if n == nil {
			return false, invalid("missing indexed node")
		}
		return yield(n)
	})
}

// VisitExactNameContext streams exact-name index rows in symbol ID order.
func (s *Snapshot) VisitExactNameContext(ctx context.Context, name string, visit func(*graph.Node) error) error {
	prefix := keyStrings([]byte{familyName, nameExact}, name)
	return s.scanIndexedNodes(ctx, prefix, decodeNode, func(n *graph.Node) (bool, error) {
		if n.Name != name {
			return false, invalid("exact-name node differs from its key")
		}
		return true, visit(n)
	})
}

// VisitOwnedFileNodesContext streams one literal owner and file key in ID
// order. The empty owner is an exact namespace, not a wildcard.
func (s *Snapshot) VisitOwnedFileNodesContext(ctx context.Context, owner, path string, visit func(*graph.Node) error) error {
	return scan(ctx, s, keyStrings([]byte{familyFile}, owner, path), func(key, raw []byte) (bool, error) {
		id := string(raw)
		if id == "" || !bytes.Equal(key, keyStrings([]byte{familyFile}, owner, path, id)) {
			return false, invalid("file index identity differs from its key")
		}
		n, err := s.GetNodeContext(ctx, id)
		if err != nil {
			return false, err
		}
		if n == nil || n.ID != id || n.RepoPrefix != owner || n.FilePath != path {
			return false, invalid("file index identity differs from its node")
		}
		return true, visit(n)
	})
}

func asciiNameFold(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

func nameCandidateHeader(n *graph.Node) *graph.Node {
	return &graph.Node{ID: n.ID, Kind: n.Kind, Name: n.Name, FilePath: n.FilePath, RepoPrefix: n.RepoPrefix, WorkspaceID: n.WorkspaceID, ProjectID: n.ProjectID}
}

func (s *Snapshot) filterNameCandidate(ctx context.Context, n *graph.Node, filter graph.NameSearchFilter) (allowed bool, full *graph.Node, err error) {
	if filter.FullNode && n.FilePath == "" {
		full, err := s.GetNodeContext(ctx, n.ID)
		if err != nil {
			return false, nil, err
		}
		if full == nil {
			return false, nil, invalid("missing indexed node")
		}
		return filter.Allows(full), full, nil
	}
	return filter.Allows(nameCandidateHeader(n)), nil, nil
}

// Intersect a bounded subset of the distinct longest byte grams in ID order.
// The caller still checks the full name predicate.
func (s *Snapshot) scanNameGramNodes(ctx context.Context, folded string, decode decodeRow[*graph.Node], yield func(*graph.Node) (bool, error)) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	const maxGramPostings = 8
	width := min(3, len(folded))
	// Spread the selected grams across the needle without opening an iterator
	// for every distinct gram of a long name.
	stride := (len(folded)-width)/maxGramPostings + 1
	var prefixes [][]byte
	seen := make(map[string]bool)
	for i := 0; i+width <= len(folded); i += stride {
		gram := folded[i : i+width]
		if !seen[gram] {
			seen[gram] = true
			prefixes = append(prefixes, keyStrings([]byte{familyName, nameGram}, gram))
		}
	}
	if len(prefixes) == 1 {
		return s.scanIndexedNodes(ctx, prefixes[0], decode, yield)
	}
	cursors := make([]snapshotIterator, 0, len(prefixes))
	for _, prefix := range prefixes {
		i, openErr := s.snap.NewIterWithContext(ctx, &pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
		if openErr != nil {
			return openErr
		}
		defer func() { err = errors.Join(err, i.Close()) }()
		if !i.First() {
			return errors.Join(ctx.Err(), i.Error())
		}
		cursors = append(cursors, i)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Each key is the gram prefix followed by the same encoded node ID.
		// Seek lagging postings to the largest head, then repeat until equal.
		largest := 0
		for j := 1; j < len(cursors); j++ {
			if bytes.Compare(cursors[j].Key()[len(prefixes[j]):], cursors[largest].Key()[len(prefixes[largest]):]) > 0 {
				largest = j
			}
		}
		idKey := cursors[largest].Key()[len(prefixes[largest]):]
		aligned := true
		for j, i := range cursors {
			if bytes.Equal(i.Key()[len(prefixes[j]):], idKey) {
				continue
			}
			aligned = false
			if !i.SeekGE(append(bytes.Clone(prefixes[j]), idKey...)) {
				return errors.Join(ctx.Err(), i.Error())
			}
		}
		if !aligned {
			continue
		}
		id, tail, err := readKeyString(idKey)
		if err != nil || len(tail) != 0 {
			return invalid("name gram node key")
		}
		n, err := point(s, keyStrings([]byte{familyNode}, id), decode)
		if err != nil {
			return err
		}
		if n == nil {
			return invalid("missing indexed node")
		}
		more, err := yield(n)
		if err != nil || !more {
			return err
		}
		// Advancing just one cursor is enough; the others will seek forward.
		if !cursors[0].Next() {
			return errors.Join(ctx.Err(), cursors[0].Error())
		}
	}
}

func (s *Snapshot) FindNodesByNameContainingFilteredContext(ctx context.Context, needle string, limit int, filter graph.NameSearchFilter) ([]*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if needle == "" {
		return nil, nil
	}
	// SQLite's LIKE folds ASCII only. The broader Unicode gram index is a
	// candidate superset; the final predicate preserves the narrower match.
	needle, _, _ = strings.Cut(needle, "\x00")
	var out []*graph.Node
	var top projectedNameHeap
	projected := filter.ProjectedID != nil && limit > 0
	accept := func(n *graph.Node) (bool, error) {
		// Gram postings visit stored IDs in ascending byte order. If the
		// smallest possible projected ID from here exceeds the worst
		// retained ID, no later row can enter the heap.
		if projected && len(top) == limit && filter.ProjectedIDLowerBound != nil && filter.ProjectedIDLowerBound(n.ID) > top[0].sortID {
			return false, nil
		}
		head, _, _ := strings.Cut(n.Name, "\x00")
		if n.Name == "" || !strings.Contains(asciiNameFold(head), asciiNameFold(needle)) {
			return true, nil
		}
		allowed, full, err := s.filterNameCandidate(ctx, n, filter)
		if err != nil {
			return false, err
		}
		if !allowed {
			return true, nil
		}
		if projected {
			sortNode := n
			if full != nil {
				sortNode = full
			}
			sortID := filter.ProjectedID(sortNode)
			if len(top) < limit {
				heap.Push(&top, projectedNameKey{n.ID, sortID})
			} else if sortID < top[0].sortID {
				top[0] = projectedNameKey{n.ID, sortID}
				heap.Fix(&top, 0)
			}
			return true, nil
		}
		if full == nil {
			full, err = s.GetNodeContext(ctx, n.ID)
			if err != nil {
				return false, err
			}
		}
		out = append(out, full)
		return limit <= 0 || len(out) < limit, nil
	}
	var err error
	if needle == "" {
		err = scan(ctx, s, []byte{familyNode}, func(_, raw []byte) (bool, error) {
			n, e := decodeNodeLight(raw)
			if e != nil {
				return false, e
			}
			return accept(n)
		})
	} else {
		err = s.scanNameGramNodes(ctx, strings.ToLower(needle), decodeNodeLight, accept)
	}
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if projected {
		slices.SortFunc(top, func(a, b projectedNameKey) int { return cmp.Compare(a.sortID, b.sortID) })
		out = make([]*graph.Node, 0, len(top))
		for _, key := range top {
			n, err := s.GetNodeContext(ctx, key.id)
			if err != nil {
				return nil, err
			}
			if n == nil {
				return nil, invalid("missing ranked node")
			}
			out = append(out, n)
		}
	}
	return out, nil
}

type projectedNameKey struct{ id, sortID string }

type projectedNameHeap []projectedNameKey

func (h projectedNameHeap) Len() int           { return len(h) }
func (h projectedNameHeap) Less(i, j int) bool { return h[i].sortID > h[j].sortID }
func (h projectedNameHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *projectedNameHeap) Push(x any)        { *h = append(*h, x.(projectedNameKey)) }
func (h *projectedNameHeap) Pop() any {
	last := (*h)[len(*h)-1]
	*h = (*h)[:len(*h)-1]
	return last
}

func (s *Snapshot) FindFoldedNameCandidatesContext(ctx context.Context, needle string, limit int, filter graph.NameSearchFilter) ([]*graph.Node, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if needle == "" || limit <= 0 {
		return nil, false, fmt.Errorf("store_pebble: invalid folded-name candidate head")
	}
	ranked := graph.NewFoldedNameCandidateSet(needle, limit)
	err := s.scanNameGramNodes(ctx, strings.ToLower(needle), decodeNodeLight, func(n *graph.Node) (bool, error) {
		allowed, full, err := s.filterNameCandidate(ctx, n, filter)
		if err != nil {
			return false, err
		}
		if allowed {
			sortNode := n
			if full != nil {
				sortNode = full
			}
			sortID := n.ID
			if filter.ProjectedID != nil {
				sortID = filter.ProjectedID(sortNode)
			}
			ranked.AddWithSortID(graph.NodeSearchKey{ID: n.ID, Kind: n.Kind, Name: n.Name, FilePath: n.FilePath, RepoPrefix: n.RepoPrefix, WorkspaceID: n.WorkspaceID, ProjectID: n.ProjectID}, sortID)
		}
		return true, nil
	})
	if err != nil {
		return nil, false, err
	}
	keys := ranked.Keys()
	out := make([]*graph.Node, 0, len(keys))
	for _, key := range keys {
		n, err := s.GetNodeContext(ctx, key.ID)
		if err != nil {
			return nil, false, err
		}
		if n == nil {
			return nil, false, invalid("missing ranked node")
		}
		out = append(out, n)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return out, ranked.More(), nil
}

func (s *Snapshot) FindNodesByNameBounded(ctx context.Context, name string, scope graph.LocalizationNodeScope, limit int) (graph.BoundedNodeProjection, error) {
	if name == "" || limit <= 0 {
		return graph.BoundedNodeProjection{}, nil
	}
	return s.localizedNodes(ctx, [][]byte{keyStrings([]byte{familyName, nameExact}, name)}, scope, limit)
}

func (s *Snapshot) FindFileNodesBounded(ctx context.Context, path string, scope graph.LocalizationNodeScope, limit int) (graph.BoundedNodeProjection, error) {
	if path == "" || limit <= 0 {
		return graph.BoundedNodeProjection{}, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return graph.BoundedNodeProjection{}, ctx.Err()
	}
	if scope.ExcludesFile(path) {
		return graph.BoundedNodeProjection{}, nil
	}
	var prefixes [][]byte
	for _, repo := range s.repos() {
		if len(scope.RepoAllow) == 0 || repo == "" || scope.RepoAllow[repo] {
			prefixes = append(prefixes, keyStrings([]byte{familyFile}, repo, path))
		}
	}
	if err := s.ReadError(); err != nil {
		return graph.BoundedNodeProjection{}, err
	}
	return s.localizedNodes(ctx, prefixes, scope, limit)
}

func (s *Snapshot) localizedNodes(ctx context.Context, prefixes [][]byte, scope graph.LocalizationNodeScope, limit int) (graph.BoundedNodeProjection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var out graph.BoundedNodeProjection
	decode := decodeNodeSummary
	if scope.ExcludeTests {
		decode = func(raw []byte) (*graph.Node, error) {
			full, err := decodeNode(raw)
			if err != nil {
				return nil, err
			}
			n := nodeSummary(full)
			if isTest, _ := full.Meta["is_test"].(bool); isTest {
				n.Meta = map[string]any{"is_test": true}
			}
			return n, nil
		}
	}
	inspected := 0
	// The SQL predicate applies structural scope before its inspection counter.
	structural := graph.LocalizationNodeScope{WorkspaceID: scope.WorkspaceID, ProjectID: scope.ProjectID, RepoAllow: scope.RepoAllow, Kinds: scope.Kinds, ExcludeKinds: scope.ExcludeKinds}
	for _, prefix := range prefixes {
		seen := 0
		err := s.scanIndexedNodes(ctx, prefix, decode, func(n *graph.Node) (bool, error) {
			if !structural.Allows(n) {
				return true, nil
			}
			inspected++
			if err := scope.CheckInspection(inspected); err != nil {
				return false, err
			}
			if !scope.Allows(n) {
				return true, nil
			}
			seen++
			i, _ := slices.BinarySearchFunc(out.Nodes, n, func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) })
			if len(out.Nodes) < limit {
				out.Nodes = append(out.Nodes, nil)
			} else {
				out.Truncated = true
				if i >= limit {
					return seen <= limit, nil
				}
			}
			copy(out.Nodes[i+1:], out.Nodes[i:])
			out.Nodes[i] = n
			return seen <= limit, nil
		})
		if err != nil {
			return graph.BoundedNodeProjection{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return graph.BoundedNodeProjection{}, err
	}
	if out.Nodes == nil {
		out.Nodes = []*graph.Node{}
	}
	out.Nodes = out.Nodes[:len(out.Nodes):len(out.Nodes)]
	out.Total = len(out.Nodes)
	if out.Truncated {
		out.Total++
	}
	return out, nil
}
