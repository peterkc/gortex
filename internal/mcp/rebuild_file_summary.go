package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// These are the raw batches lent to the Native reducer. Keep one copy of
// each directional batch, even for edges represented in both directions.
type rebuildFileSummaryBatches struct {
	nodes              []*graph.Node
	ids                []string
	outgoing, incoming map[string][]*graph.Edge
	importers          map[string]*graph.Node
}

func rebuildFileSummaryContext(ctx context.Context, read *rebuildRead, path string, countsOnly, includeDependents bool) (*query.SubGraph, []string, error) {
	rows, err := collectRebuildFileSummary(ctx, read, path, includeDependents)
	if err != nil {
		return nil, nil, err
	}
	result := reduceFileSummary(rows.nodes, rows.ids, rows.outgoing, rows.incoming, countsOnly)
	var deps []string
	if includeDependents {
		deps = fileSummaryDependents(path, fileSummaryImporterIDs(rows.incoming[path]), rows.importers)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return result, deps, nil
}

func collectRebuildFileSummary(ctx context.Context, read *rebuildRead, path string, includeDependents bool) (rebuildFileSummaryBatches, error) {
	snap, owner := read.snapshot, read.checkout.RepoPrefix
	if err := errors.Join(ctx.Err(), snap.ReadError()); err != nil {
		return rebuildFileSummaryBatches{}, err
	}
	// Use the same physical-row ceiling as Native's file read transaction.
	// Count before append; a projection error cannot lend partial batches.
	remaining := graph.ContractProjectionRowLimit
	consumeRow := func() error {
		if remaining == 0 {
			return graph.ErrContractProjectionLimit
		}
		remaining--
		return nil
	}
	var rows rebuildFileSummaryBatches
	fileNodes := make(map[string]*graph.Node)
	err := snap.VisitOwnedFileNodesContext(ctx, owner, path, func(n *graph.Node) error {
		if err := consumeRow(); err != nil {
			return err
		}
		rows.nodes = append(rows.nodes, n)
		fileNodes[n.ID] = n
		return nil
	})
	if err != nil || len(rows.nodes) == 0 {
		return rebuildFileSummaryBatches{}, err
	}
	rows.ids = fileSummaryIDs(rows.nodes)
	rows.outgoing = make(map[string][]*graph.Edge)
	rows.incoming = make(map[string][]*graph.Edge)
	if includeDependents {
		rows.importers = make(map[string]*graph.Node)
	}
	checkedNode := func(id string) (*graph.Node, error) {
		if n := fileNodes[id]; n != nil {
			return n, nil
		}
		n, err := snap.GetNodeContext(ctx, id)
		if err == nil && n != nil && (n.ID != id || n.RepoPrefix != owner) {
			return nil, fmt.Errorf("file summary endpoint %q has a different identity or owner", id)
		}
		// A checked miss is allowed: Native preserves edges to absent
		// external/unresolved targets and uses importer IDs as a fallback.
		return n, err
	}
	scan := func(id string, dir graph.Direction, batch map[string][]*graph.Edge) error {
		return snap.VisitProfileAdjacencyContext(ctx, id, dir, nil, nil, func(e *graph.Edge, _ [16]byte) error {
			if err := consumeRow(); err != nil {
				return err
			}
			other := e.To
			if dir == graph.DirectionBackward {
				other = e.From
			}
			n, err := checkedNode(other)
			if err != nil {
				return err
			}
			if includeDependents && dir == graph.DirectionBackward && id == path && e.Kind == graph.EdgeImports && n != nil && rows.importers[e.From] == nil {
				if fileNodes[e.From] == nil {
					if err := consumeRow(); err != nil {
						return err
					}
				}
				rows.importers[e.From] = n
			}
			batch[id] = append(batch[id], e)
			return nil
		})
	}
	for _, id := range rows.ids {
		if err := scan(id, graph.DirectionForward, rows.outgoing); err != nil {
			return rebuildFileSummaryBatches{}, err
		}
		// SQLite's outgoing site index orders by line and kind. Keep the
		// checked D61 identity order within each same-line, same-kind group.
		slices.SortStableFunc(rows.outgoing[id], func(a, b *graph.Edge) int {
			return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Kind, b.Kind))
		})
		// Incoming keys already walk kind and D61 identity within this target.
		if err := scan(id, graph.DirectionBackward, rows.incoming); err != nil {
			return rebuildFileSummaryBatches{}, err
		}
	}
	// A detached file ID is read for dependents only, not added to the
	// subgraph's reducer IDs. If path was already scanned, don't scan twice.
	if includeDependents && fileNodes[path] == nil {
		if _, err := checkedNode(path); err != nil {
			return rebuildFileSummaryBatches{}, err
		}
		if err := scan(path, graph.DirectionBackward, rows.incoming); err != nil {
			return rebuildFileSummaryBatches{}, err
		}
	}
	if err := errors.Join(ctx.Err(), snap.ReadError()); err != nil {
		return rebuildFileSummaryBatches{}, err
	}
	return rows, nil
}
