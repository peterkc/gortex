package mcp

import (
	"context"
	"errors"
	"strconv"

	"github.com/zzet/gortex/internal/graph"
)

// Each replay observes the same checked snapshot and the same D61 order.
// A visitor error stops the replay and reaches its caller unchanged.
type rebuildUsageScan func(yield func(*graph.Edge, *graph.Node) error) error

var errUsageReplayDone = errors.New("usage replay complete")

// Keep Native's global switch: if even one admitted edge has extra sites,
// primary rows are deduplicated too. Real rows must win over all clones.
func expandRebuildUsageSites(ctx context.Context, raw rebuildUsageScan) (rebuildUsageScan, error) {
	err := raw(func(e *graph.Edge, _ *graph.Node) error {
		if len(graph.CallSites(e)) != 0 {
			return errUsageReplayDone
		}
		return ctx.Err()
	})
	if err != errUsageReplayDone {
		return raw, err
	}
	events := func(yield func(*graph.Edge, *graph.Node) error) error {
		if err := raw(yield); err != nil {
			return err
		}
		return raw(func(e *graph.Edge, source *graph.Node) error {
			for _, site := range graph.CallSites(e) {
				if err := ctx.Err(); err != nil {
					return err
				}
				file, line := graph.SplitCallSite(site)
				if file == "" {
					continue
				}
				clone := *e
				clone.FilePath, clone.Line = file, line
				if err := yield(&clone, source); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return firstRebuildUsageRow(ctx, events, func(e *graph.Edge) string {
		// This is the exact Native site key (ignores kind and original To).
		return e.From + "\x00" + e.FilePath + ":" + strconv.Itoa(e.Line)
	}), nil
}

// firstRebuildUsageRow preserves the first row for each key in replay order.
// Incoming storage keys do not group duplicate sites. Check a bounded window
// of candidate keys against an ordered replay rather than holding every site
// in memory. Ordinary rows without call_sites do not take the expansion path.
func firstRebuildUsageRow[K comparable](ctx context.Context, scan rebuildUsageScan, key func(*graph.Edge) K) rebuildUsageScan {
	const window = 256
	return func(yield func(*graph.Edge, *graph.Node) error) error {
		type row struct {
			edge   *graph.Edge
			source *graph.Node
			keep   bool
		}
		batch := make([]row, 0, window)
		first := make(map[K]int, window)
		base := 0
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			for i := range batch {
				k := key(batch[i].edge)
				if _, found := first[k]; !found {
					first[k] = i
				}
			}
			ordinal := 0
			err := scan(func(e *graph.Edge, _ *graph.Node) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				k := key(e)
				if i, found := first[k]; found {
					batch[i].keep = ordinal == base+i
					delete(first, k)
				}
				ordinal++
				if len(first) == 0 {
					return errUsageReplayDone
				}
				return nil
			})
			if err != nil && err != errUsageReplayDone {
				return err
			}
			if len(first) != 0 {
				return errors.New("usage replay did not repeat its input rows")
			}
			for _, r := range batch {
				if r.keep {
					if err := yield(r.edge, r.source); err != nil {
						return err
					}
				}
			}
			base += len(batch)
			clear(batch)
			batch = batch[:0]
			return nil
		}
		if err := scan(func(e *graph.Edge, source *graph.Node) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			batch = append(batch, row{edge: e, source: source})
			if len(batch) == window {
				return flush()
			}
			return nil
		}); err != nil {
			return err
		}
		return flush()
	}
}
