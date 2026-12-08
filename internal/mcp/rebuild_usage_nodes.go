package mcp

import (
	"context"
	"maps"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// rebuildUsageNodes matches Native's per-leg ID order and direct-first merge.
// Scans replay the same scoped inputs from a pinned view. Only the current
// window is held before yield, regardless of the size of either leg.
func rebuildUsageNodes(ctx context.Context, seed *graph.Node, direct rebuildUsageScan, delegateSeed *graph.Node, delegate rebuildUsageScan) func(func(*graph.Node) error) error {
	visitSources := func(seed *graph.Node, scan rebuildUsageScan, visit func(*graph.Node)) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seed != nil {
			visit(seed)
		}
		if err := scan(func(_ *graph.Edge, source *graph.Node) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if source != nil {
				visit(source)
			}
			return nil
		}); err != nil {
			return err
		}
		return ctx.Err()
	}
	return func(yield func(*graph.Node) error) error {
		const window = 256
		batch := make(map[string]*graph.Node)
		emitLeg := func(legSeed *graph.Node, scan rebuildUsageScan, skipDirect bool) error {
			var after string
			for first := true; ; first = false {
				var through string
				more := false
				// Keep the smallest window. Compact in batches so we don't
				// sort on every insertion when the scan is out of ID order.
				compact := func() []string {
					keys := slices.Sorted(maps.Keys(batch))
					if len(keys) <= window {
						return keys
					}
					more, through = true, keys[window-1]
					for _, id := range keys[window:] {
						delete(batch, id)
					}
					return keys[:window]
				}
				if err := visitSources(legSeed, scan, func(n *graph.Node) {
					if (!first && n.ID <= after) || (more && n.ID > through) {
						return
					}
					if _, exists := batch[n.ID]; !exists {
						batch[n.ID] = n
					}
					if len(batch) == 2*window {
						compact()
					}
				}); err != nil {
					return err
				}
				keys := compact()
				if skipDirect && len(keys) != 0 {
					if err := visitSources(seed, direct, func(n *graph.Node) {
						delete(batch, n.ID)
					}); err != nil {
						return err
					}
				}
				for _, id := range keys {
					if err := ctx.Err(); err != nil {
						return err
					}
					if n := batch[id]; n != nil {
						if err := yield(n); err != nil {
							return err
						}
					}
				}
				if !more {
					return ctx.Err()
				}
				// Advance by the unfiltered window, even if every ID in
				// this delegate window was already emitted by direct.
				after = through
				clear(batch)
			}
		}
		if err := emitLeg(seed, direct, false); err != nil || delegate == nil {
			return err
		}
		clear(batch)
		return emitLeg(delegateSeed, delegate, true)
	}
}
