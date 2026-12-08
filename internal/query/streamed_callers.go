package query

import (
	"container/heap"
	"context"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

// GetStreamedCallers walks checked incoming Calls, Matches and References,
// using the Native per-node admission order and cap. The seed is already
// scope-checked. Only a checked builtin stub ID may have a nil seed node.
//
// scan supplies eligible edges and their live, non-nil source nodes, with
// ownership and test exclusion already applied. Its total counts Native
// visible adjacency before kind and eligibility filtering. Both scans must
// replay the same eligible rows in Native reader order from one pinned view.
// scan calls visit synchronously and returns any visit error. The edge and
// node values must remain valid and unchanged after each visit.
func GetStreamedCallers(ctx context.Context, seedID string, seed *graph.Node, opts QueryOptions, scan func(context.Context, string, func(*graph.Edge, *graph.Node) error) (total int, err error)) (*SubGraph, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if (seed == nil && !graph.IsBuiltinStub(seedID)) || (seed != nil && seed.ID != seedID) {
		return nil, fmt.Errorf("streamed callers: invalid seed %q", seedID)
	}
	if opts.Depth <= 0 {
		opts.Depth = 3
	}
	if opts.Limit <= 0 {
		opts.Limit = 50
	}

	sg := &SubGraph{}
	if seed != nil {
		sg.Nodes = append(sg.Nodes, seed)
	}
	visited := map[string]bool{seedID: true}
	walk := func(cur string) error {
		return streamCallerHop(ctx, cur, opts.Limit-len(sg.Nodes), visited, sg, scan)
	}
	first := len(sg.Nodes)
	if first < opts.Limit {
		if err := walk(seedID); err != nil {
			return nil, err
		}
	}
	// Each completed layer adds the next frontier to the result's node slice.
	for depth := 1; depth < opts.Depth && first < len(sg.Nodes) && !sg.Truncated; depth++ {
		end := len(sg.Nodes)
		for ; first < end && !sg.Truncated; first++ {
			if err := walk(sg.Nodes[first].ID); err != nil {
				return nil, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Native counts the visited seed even when it has no rendered node.
	sg.TotalNodes, sg.TotalEdges = len(visited), len(sg.Edges)
	if opts.Detail == "brief" {
		stripMeta(sg)
	}
	return sg, nil
}

func streamCallerHop(ctx context.Context, cur string, remaining int, visited map[string]bool, sg *SubGraph, scan func(context.Context, string, func(*graph.Edge, *graph.Node) error) (int, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	best := callerFirstSites{positions: make(map[string]int)}
	ordinal := 0
	total, err := scan(ctx, cur, func(edge *graph.Edge, node *graph.Node) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !visited[node.ID] {
			best.consider(edge, ordinal, remaining)
		}
		ordinal++
		return nil
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil || ordinal == 0 {
		return err
	}

	// Native sorts when all visible rows could fill the budget, even when
	// some are ineligible or revisit a node. The cap cuts immediately after
	// the first edge of the last admitted node, not after all rows from it.
	sorted := total >= remaining
	var cutoff *callerFirstSite
	if sorted && len(best.sites) == remaining {
		cutoff = &best.sites[0]
	}
	admit := func(node *graph.Node) {
		visited[node.ID] = true
		sg.Nodes = append(sg.Nodes, node)
	}
	start := len(sg.Edges)
	ordinal = 0
	_, err = scan(ctx, cur, func(edge *graph.Edge, node *graph.Node) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		i := ordinal
		ordinal++
		if cutoff != nil && callerSiteBefore(&cutoff.edge, cutoff.ordinal, edge, i) {
			return nil
		}
		sg.Edges = append(sg.Edges, edge)
		if sorted {
			if idx, ok := best.positions[node.ID]; ok && best.sites[idx].ordinal == i {
				best.sites[idx].node = node
			}
		} else if !visited[node.ID] {
			admit(node)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if sorted {
		suffix := sg.Edges[start:]
		SortEdgesForPage(suffix)
		for _, edge := range suffix {
			if idx, ok := best.positions[edge.From]; ok {
				admit(best.sites[idx].node)
				delete(best.positions, edge.From)
			}
		}
	}
	// Native reports truncation even when the last admitted edge exhausted
	// the stream exactly. A budget already full at entry never scans at all.
	sg.Truncated = cutoff != nil
	return ctx.Err()
}

// callerFirstSite retains only the comparator fields, not the edge payload.
// The node from the retained first site is set during replay.
type callerFirstSite struct {
	edge    graph.Edge
	ordinal int
	node    *graph.Node
}

func callerSiteBefore(a *graph.Edge, ai int, b *graph.Edge, bi int) bool {
	return edgePageLess(a, b) || (ai < bi && !edgePageLess(b, a))
}

// callerFirstSites is an indexed max heap of the best first sites for at
// most the remaining number of distinct, unvisited sources. Its root is the
// worst retained site. Neither repeated sites nor discarded sources grow it.
type callerFirstSites struct {
	sites     []callerFirstSite
	positions map[string]int
}

func (h callerFirstSites) Len() int { return len(h.sites) }
func (h callerFirstSites) Less(i, j int) bool {
	a, b := &h.sites[j], &h.sites[i]
	return callerSiteBefore(&a.edge, a.ordinal, &b.edge, b.ordinal)
}
func (h callerFirstSites) Swap(i, j int) {
	h.sites[i], h.sites[j] = h.sites[j], h.sites[i]
	h.positions[h.sites[i].edge.From], h.positions[h.sites[j].edge.From] = i, j
}
func (h *callerFirstSites) Push(v any) {
	site := v.(callerFirstSite)
	h.positions[site.edge.From] = len(h.sites)
	h.sites = append(h.sites, site)
}
func (h *callerFirstSites) Pop() any {
	n := len(h.sites) - 1
	site := h.sites[n]
	delete(h.positions, site.edge.From)
	h.sites[n] = callerFirstSite{}
	h.sites = h.sites[:n]
	return site
}

func (h *callerFirstSites) consider(edge *graph.Edge, ordinal, limit int) {
	idx, retained := h.positions[edge.From]
	if !retained && h.Len() == limit {
		idx = 0
	}
	if retained || h.Len() == limit {
		old := &h.sites[idx]
		if !callerSiteBefore(edge, ordinal, &old.edge, old.ordinal) {
			return
		}
	}
	site := callerFirstSite{ordinal: ordinal, edge: graph.Edge{
		From: edge.From, To: edge.To, Kind: edge.Kind, FilePath: edge.FilePath, Line: edge.Line,
		Origin: effectiveOrigin(edge), Confidence: edge.Confidence, ConfidenceLabel: edge.ConfidenceLabel,
	}}
	if !retained && h.Len() < limit {
		heap.Push(h, site)
		return
	}
	delete(h.positions, h.sites[idx].edge.From)
	h.sites[idx] = site
	h.positions[edge.From] = idx
	heap.Fix(h, idx)
}
