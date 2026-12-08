package analysis

import (
	"bytes"
	"cmp"
	"container/heap"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// StreamedAdjacencyEdge holds only the facts needed after visiting a row.
type StreamedAdjacencyEdge struct {
	To       string
	Kind     graph.EdgeKind
	Weight   float64
	Line     int
	Identity [16]byte
}

func compareStreamedAdjacencyEdges(a, b StreamedAdjacencyEdge) int {
	if c := cmp.Compare(a.To, b.To); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Line, b.Line); c != 0 {
		return c
	}
	return bytes.Compare(a.Identity[:], b.Identity[:])
}

// BuildStreamedAdjacencySnapshot selects the same bounded neighborhood as the
// batch builder, with explicit identity order for equal (from, to, kind) keys.
// visit reads only call/reference rows and may scan past the retained limits.
// present checks endpoint eligibility without hydrating a full node.
func BuildStreamedAdjacencySnapshot(roots []string, depth, maxNodes, maxEdges int,
	present func(string) (bool, error), visit func(string, func(StreamedAdjacencyEdge) error) error,
) (*AdjacencySnapshot, error) {
	seen := make(map[string]struct{})
	frontier := make([]string, 0, min(len(roots), maxNodes))
	for _, id := range uniqueSortedIDs(roots) {
		if len(seen) == maxNodes {
			break
		}
		ok, err := present(id)
		if err != nil {
			return nil, err
		}
		if ok {
			seen[id] = struct{}{}
			frontier = append(frontier, id)
		}
	}
	type retained struct {
		from string
		edge StreamedAdjacencyEdge
	}
	edges := make([]retained, 0, min(len(roots)*4, maxEdges))
	for level := 0; level < depth && len(frontier) != 0 && len(edges) < maxEdges; level++ {
		var next []string
		for _, from := range frontier {
			if len(edges) == maxEdges {
				break
			}
			// The batch walk processes sources and then targets in ID order.
			// First find the earliest eligible new IDs for the remaining node
			// slots. A second scan retains only the winning edges. Picking edges
			// first would let many parallel links hide an eligible target.
			limit := maxNodes - len(seen)
			targets := make(map[string]struct{})
			if limit > 0 {
				q := boundedMinSet[string]{compare: cmp.Compare[string]}
				if err := visit(from, func(edge StreamedAdjacencyEdge) error {
					id := edge.To
					if _, ok := seen[id]; ok {
						return nil
					}
					if _, ok := targets[id]; ok || !q.accepts(id, limit) {
						return nil
					}
					ok, err := present(id)
					if err != nil || !ok {
						return err
					}
					if len(q.items) == limit {
						delete(targets, q.items[0])
					}
					q.keep(id, limit)
					targets[id] = struct{}{}
					return nil
				}); err != nil {
					return nil, err
				}
			}
			room := maxEdges - len(edges)
			q := boundedMinSet[StreamedAdjacencyEdge]{compare: compareStreamedAdjacencyEdges}
			if err := visit(from, func(edge StreamedAdjacencyEdge) error {
				_, known := seen[edge.To]
				_, selected := targets[edge.To]
				if (known || selected) && q.accepts(edge, room) {
					q.keep(edge, room)
				}
				return nil
			}); err != nil {
				return nil, err
			}
			slices.SortFunc(q.items, compareStreamedAdjacencyEdges)
			for _, edge := range q.items {
				if _, ok := seen[edge.To]; !ok {
					seen[edge.To] = struct{}{}
					next = append(next, edge.To)
				}
				edges = append(edges, retained{from: from, edge: edge})
			}
		}
		slices.Sort(next)
		frontier = next
	}
	result, _ := assembleBoundedAdjacency(&AdjacencySnapshot{}, seen, func(add func(string, string, float64)) {
		for _, row := range edges {
			add(row.from, row.edge.To, row.edge.Weight)
		}
	}, true, BoundedAdjacencyStats{})
	return result, nil
}

// boundedMinSet keeps the least items in a max heap, so a rejected row never
// extends the backing slice. The caller handles uniqueness where required.
type boundedMinSet[T any] struct {
	items   []T
	compare func(T, T) int
}

func (h *boundedMinSet[T]) Len() int           { return len(h.items) }
func (h *boundedMinSet[T]) Less(i, j int) bool { return h.compare(h.items[i], h.items[j]) > 0 }
func (h *boundedMinSet[T]) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *boundedMinSet[T]) Push(x any)         { h.items = append(h.items, x.(T)) }
func (h *boundedMinSet[T]) Pop() any {
	last := len(h.items) - 1
	x := h.items[last]
	var zero T
	h.items[last] = zero
	h.items = h.items[:last]
	return x
}

func (h *boundedMinSet[T]) accepts(x T, limit int) bool {
	return len(h.items) < limit || h.compare(x, h.items[0]) < 0
}

func (h *boundedMinSet[T]) keep(x T, limit int) {
	if len(h.items) < limit {
		heap.Push(h, x)
		return
	}
	h.items[0] = x
	heap.Fix(h, 0)
}
