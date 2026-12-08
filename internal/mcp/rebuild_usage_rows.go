package mcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// A raw leg supplies only the already checked, eligible edges in the stored
// D61 order. Endpoint joins happen before expansion, as in Native.
func (w *rebuildUsageAliasWalk) rawLeg(id string, target *graph.Node) rebuildUsageScan {
	return func(yield func(*graph.Edge, *graph.Node) error) error {
		stopped := false
		err := w.rows.read.snapshot.ScanProfileAdjacencyContext(w.ctx, id, graph.DirectionBackward, nil, nil, func(e *graph.Edge, _ [16]byte) (bool, error) {
			if !query.IsUsageEdgeKind(e.Kind) {
				return true, nil
			}
			// Of the Native usage kinds, only provides/consumes are
			// framework-contract kinds. They do not name callable code.
			if target != nil && (target.Kind == graph.KindFunction || target.Kind == graph.KindMethod) &&
				(e.Kind == graph.EdgeProvides || e.Kind == graph.EdgeConsumes) {
				return true, nil
			}
			from, err := w.rows.read.snapshot.GetNodeContext(w.ctx, e.From)
			if err != nil {
				return false, err
			}
			if from == nil || from.ID != e.From {
				return false, fmt.Errorf("usage endpoint %q is not available on the pinned snapshot: %w", e.From, errors.ErrUnsupported)
			}
			if !w.rows.owns(from) || (w.rows.opts.ExcludeTests && graph.NodeIsTest(w, from)) {
				return w.err == nil, w.err
			}
			err = yield(e, from)
			if err == errUsageReplayDone {
				// Keep a close/read failure separate from the local stop.
				stopped = true
				return false, nil
			}
			return err == nil, err
		})
		if err == nil && stopped {
			return errUsageReplayDone
		}
		return err
	}
}

func (w *rebuildUsageAliasWalk) logicalRows(directRaw, delegateRaw rebuildUsageScan) (rebuildUsageScan, error) {
	direct, err := expandRebuildUsageSites(w.ctx, directRaw)
	if err != nil || delegateRaw == nil {
		return direct, err
	}
	delegate, err := expandRebuildUsageSites(w.ctx, delegateRaw)
	if err != nil {
		return nil, err
	}
	// The legs have different To values: only the delegate leg can
	// introduce duplicate (from,to,kind,line) keys into Native's merge.
	type aliasKey struct {
		from, to string
		kind     graph.EdgeKind
		line     int
	}
	delegate = firstRebuildUsageRow(w.ctx, delegate, func(e *graph.Edge) aliasKey {
		return aliasKey{e.From, e.To, e.Kind, e.Line}
	})
	return func(yield func(*graph.Edge, *graph.Node) error) error {
		if err := direct(yield); err != nil {
			return err
		}
		return delegate(yield)
	}, nil
}

// Scan the exact Native pre-name-only rows through the tier/speculative
// filters. Keep the pre-filter totals and look for the global suppression
// trigger, not just for proof on the rows selected by the later page.
func filterRebuildUsageEvidence(ctx context.Context, rows rebuildUsageScan, minTier string, speculative bool) (scan rebuildUsageScan, total, suppressed int, tier *graph.TierFilteredCaveat, err error) {
	below, above, textMatched := 0, 0, 0
	bestRank, bestOrigin := -1, ""
	strong := false
	err = rows(func(e *graph.Edge, _ *graph.Node) error {
		total++
		origin := e.EffectiveOrigin()
		if minTier != "" && !graph.MeetsMinTier(origin, minTier) {
			below++
			if rank := graph.OriginRank(origin); rank > bestRank {
				bestRank, bestOrigin = rank, origin
			}
			return ctx.Err()
		}
		above++
		if speculative || !e.IsSpeculative() {
			textRank := graph.OriginRank(graph.OriginTextMatched)
			strong = strong || graph.OriginRank(origin) > textRank
			if e.Origin == graph.OriginTextMatched {
				textMatched++
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, 0, 0, nil, err
	}
	if below > 0 && above == 0 {
		tier = &graph.TierFilteredCaveat{Class: graph.TierFilteredClass, EdgesBelowMinTier: below, MaxAvailableTier: bestOrigin}
	}
	if minTier == "" && strong {
		suppressed = textMatched
	}
	return func(yield func(*graph.Edge, *graph.Node) error) error {
		return rows(func(e *graph.Edge, from *graph.Node) error {
			if (minTier != "" && !graph.MeetsMinTier(e.EffectiveOrigin(), minTier)) ||
				(!speculative && e.IsSpeculative()) || (suppressed != 0 && e.Origin == graph.OriginTextMatched) {
				return ctx.Err()
			}
			return yield(e, from)
		})
	}, total, suppressed, tier, nil
}
