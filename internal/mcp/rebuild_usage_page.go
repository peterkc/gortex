package mcp

import (
	"context"
	"maps"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// rebuildUsagePage reduces the final pre-page Native sequences. Both scans use
// the same pinned view, call yield synchronously, and stop on a yield error.
// Rows and nodes must stay valid and immutable after yield. A row's source is
// its node in the pre-page sequence, or nil if absent. The caller checks any
// read error recorded by getter, whose NodeGetter interface cannot return it.
func rebuildUsagePage(
	ctx context.Context, targetID string, limit int,
	baseTotalNodes, baseTotalEdges int, baseTruncated bool,
	getter graph.NodeGetter,
	scanEdges func(yield func(*graph.Edge, *graph.Node) error) error,
	scanNodes func(yield func(*graph.Node) error) error,
) (sg *query.SubGraph, weakUsageOnly bool, err error) {
	sg = &query.SubGraph{
		Nodes: []*graph.Node{}, Edges: []*graph.Edge{},
		TotalNodes: baseTotalNodes, TotalEdges: baseTotalEdges, Truncated: baseTruncated,
	}
	visitEdges := func(visit func(*graph.Edge, *graph.Node)) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := scanEdges(func(e *graph.Edge, from *graph.Node) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			visit(e, from)
			return nil
		}); err != nil {
			return err
		}
		return ctx.Err()
	}

	// Once the cap overflows, keep the best limit rows after each batch.
	// Earlier batches precede fresh rows, so Native's stable sort keeps the
	// first occurrences even for ties across compactions (D61).
	trim := func() {
		query.SortEdgesForPage(sg.Edges)
		clear(sg.Edges[limit:])
		sg.Edges = sg.Edges[:limit]
	}
	usageKinds := graph.UsageInboundEdgeKinds()
	var sawWeak, sawStrong bool
	var summary query.UsageSummary
	files := rebuildUsageFiles{keys: make(map[string]struct{})}
	if err := visitEdges(func(e *graph.Edge, from *graph.Node) {
		summary.NRefs++
		files.add(e, from)
		if graph.NodeIsTest(getter, from) {
			summary.NTestRefs++
		}
		if !sawStrong && slices.Contains(usageKinds, e.Kind) {
			if graph.IsWeakUsageEvidence(e) {
				sawWeak = true
			} else {
				sawStrong = true
			}
		}
		if limit > 0 {
			sg.Edges = append(sg.Edges, e)
			if len(sg.Edges)-limit == limit {
				trim()
			}
		}
	}); err != nil {
		return nil, false, err
	}
	for {
		files.compact()
		summary.NFiles += len(files.keys)
		if files.through == "" {
			break
		}
		files.after, files.through = files.through, ""
		clear(files.keys)
		if err := visitEdges(files.add); err != nil {
			return nil, false, err
		}
	}

	if summary.NRefs > 0 {
		sg.UsageSummary = &summary
	}
	var referenced map[string]struct{}
	if limit > 0 && summary.NRefs > limit {
		if len(sg.Edges) > limit {
			trim()
		}
		sg.TotalEdges, sg.TotalNodes, sg.Truncated = summary.NRefs, 0, true
		referenced = map[string]struct{}{targetID: {}}
		for _, e := range sg.Edges {
			referenced[e.From] = struct{}{}
			referenced[e.To] = struct{}{}
		}
	} else if limit <= 0 && summary.NRefs > 0 {
		// An unbounded edge slice is only the reply, never rollup scratch.
		sg.Edges = make([]*graph.Edge, 0, summary.NRefs)
		if err := visitEdges(func(e *graph.Edge, _ *graph.Node) {
			sg.Edges = append(sg.Edges, e)
		}); err != nil {
			return nil, false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := scanNodes(func(n *graph.Node) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if referenced != nil {
			sg.TotalNodes++
			if _, keep := referenced[n.ID]; !keep {
				return nil
			}
		}
		sg.Nodes = append(sg.Nodes, n)
		return nil
	}); err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return sg, sawWeak && !sawStrong, nil
}

// Each pass counts the smallest window of distinct paths strictly after the
// previous window. Compact in batches to avoid sorting on every insertion;
// when through is set, at least one path above it needs another pass.
const rebuildUsageFileWindow = 256

type rebuildUsageFiles struct {
	keys           map[string]struct{}
	after, through string
}

func (w *rebuildUsageFiles) add(e *graph.Edge, from *graph.Node) {
	file := e.FilePath
	if file == "" && from != nil {
		file = from.FilePath
	}
	if file == "" {
		file = "(unknown)"
	}
	if file <= w.after || (w.through != "" && file > w.through) {
		return
	}
	w.keys[file] = struct{}{}
	if len(w.keys) == 2*rebuildUsageFileWindow {
		w.compact()
	}
}

func (w *rebuildUsageFiles) compact() {
	if len(w.keys) <= rebuildUsageFileWindow {
		return
	}
	keys := slices.Sorted(maps.Keys(w.keys))
	w.through = keys[rebuildUsageFileWindow-1]
	for _, file := range keys[rebuildUsageFileWindow:] {
		delete(w.keys, file)
	}
}
