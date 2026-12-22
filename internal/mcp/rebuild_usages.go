package mcp

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/query"
)

// The pilot checks the pinned Full witness before invoking this leaf.
func (s *Server) handleRebuildUsages(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead) (*mcp.CallToolResult, error) {
	requested, err := req.RequireString("id")
	if err != nil {
		return mcp.NewToolResultError("id is required"), nil
	}
	resolved, invalid := s.rebuildAdmittedScope(ctx, req, IntentReach)
	if invalid != nil {
		return invalid, nil
	}
	opts := read.storedReadScope(queryOptionsForResolvedScope(resolved))
	session, scoped := s.sessionScopeOptions(ctx)
	session = read.storedReadScope(session)
	if !read.allowsScopes(opts, session, scoped) {
		return symbolNotFoundGuidance(requested), nil
	}
	if err := requireRebuildCountCoverage(ctx, read); err != nil {
		return nil, err
	}
	if rel := read.witness.Relations; rel == nil || !rel.IsolationChecked {
		return nil, &store_pebble.ErrLinksNotAvailable{}
	}
	opts.ExcludeTests = req.GetBool("exclude_tests", false)
	rows := rebuildCallerRows{read: read, opts: opts, session: session, bound: scoped}
	targets, err := rows.usageTargets(ctx, requested)
	if err != nil {
		return nil, err
	}
	id := requested
	if targets.direct != nil {
		id = targets.direct.ID
		if !rows.owns(targets.direct) {
			return symbolNotFoundGuidance(id), nil
		}
	}
	walk := &rebuildUsageAliasWalk{ctx: ctx, rows: rows}
	sg, err := s.rebuildUsageSubGraph(ctx, req, walk, id, targets, resolvedScopeHasFilter(resolved) || scoped)
	if err != nil {
		return nil, err
	}
	if err := s.projectRebuildSubGraph(read, sg); err != nil {
		return nil, err
	}
	var getter graph.NodeGetter = walk
	if read.selectedSearch() {
		getter = rebuildCallerNodeGetter(func(id string) *graph.Node {
			n := walk.GetNode(read.searchStoredID(id))
			if n == nil {
				return nil
			}
			return s.projectSearchRow(read, n)
		})
	}
	res, err := s.returnUsageReply(ctx, req, sg, getter, resolved, read)
	if walk.err != nil {
		return nil, walk.err
	}
	return res, err
}

func (s *Server) rebuildUsageSubGraph(ctx context.Context, req mcp.CallToolRequest, w *rebuildUsageAliasWalk, id string, targets rebuildUsageTargets, scoped bool) (*query.SubGraph, error) {
	direct := w.rawLeg(id, targets.direct)
	var delegate rebuildUsageScan
	var delegateSeed *graph.Node
	if n := targets.delegate; n != nil {
		delegate = w.rawLeg(n.ID, n)
		if w.rows.owns(n) {
			delegateSeed = n
		}
	}
	nodes := usageNodesScan(rebuildUsageNodes(ctx, targets.direct, direct, delegateSeed, delegate))
	logical, err := w.logicalRows(direct, delegate)
	if err != nil {
		return nil, err
	}
	if scoped && (targets.direct == nil || (delegate != nil && delegateSeed == nil)) {
		// Native scope projection prunes edges with a missing endpoint,
		// even when it independently retained those users as nodes.
		raw := logical
		logical = func(yield func(*graph.Edge, *graph.Node) error) error {
			return raw(func(e *graph.Edge, from *graph.Node) error {
				if e.To == id && targets.direct != nil || delegateSeed != nil && e.To == delegateSeed.ID {
					return yield(e, from)
				}
				return ctx.Err()
			})
		}
	}
	minTier := req.GetString("min_tier", "")
	bound, totalEdges, suppressed, tier, err := filterRebuildUsageEvidence(ctx, logical, minTier, req.GetBool("include_speculative", false))
	if err != nil {
		return nil, err
	}
	countNodes := func(nodes usageNodesScan) (int, error) {
		n := 0
		err := nodes(func(*graph.Node) error { n++; return ctx.Err() })
		return n, err
	}
	// Suppression prunes nodes but leaves the original traversal totals.
	// Those totals are refreshed only by candidate opt-in or a later row cut.
	include := minTier == graph.OriginTextMatched
	candidates, err := query.FindOwnedUsageNameOnlyCandidates(ctx, w.rows.read.snapshot, w.rows.read.checkout.RepoPrefix,
		targets.direct, include, func(n *graph.Node) (bool, error) {
			admit := w.rows.owns(n) && (!w.rows.opts.ExcludeTests || !graph.NodeIsTest(w, n))
			return admit, w.err
		}, bound)
	if err != nil {
		return nil, err
	}
	var totalNodes int
	if !include || candidates.Total <= 0 {
		totalNodes, err = countNodes(nodes)
		if err != nil {
			return nil, err
		}
	}
	if suppressed > 0 {
		nodes = pruneUsageNodes(ctx, nodes, bound, "")
	}
	if include && candidates.Total > 0 {
		nodes = appendUsageCandidateNodes(nodes, candidates.Nodes)
		totalNodes, err = countNodes(nodes)
		if err != nil {
			return nil, err
		}
		totalEdges = len(candidates.Edges)
		if err := bound(func(*graph.Edge, *graph.Node) error { totalEdges++; return ctx.Err() }); err != nil {
			return nil, err
		}
	}
	final := w.annotateRows(req, bound, candidates)
	if len(splitFlavors(req.GetString("flavor", ""))) > 0 {
		nodes = pruneUsageNodes(ctx, nodes, final, id)
	}
	sg, weak, err := rebuildUsagePage(ctx, id, req.GetInt("limit", 50), totalNodes, totalEdges, false, w, final, nodes)
	if err != nil {
		return nil, err
	}
	if w.err != nil {
		return nil, w.err
	}
	if len(sg.Edges) == 0 && totalEdges == 0 && !scoped && minTier == "" {
		// An unscoped zero with no original edge keeps Native's nil shape.
		sg.Edges = nil
	}
	sg.TextMatchedSuppressed, sg.TierFiltered, sg.NameOnlyCandidates = suppressed, tier, candidates.Total
	if suppressed > 0 && targets.direct != nil && targets.direct.FilePath != "" {
		if file := w.GetNode(targets.direct.FilePath); file != nil && file.Kind == graph.KindFile {
			if stale, _ := file.Meta[graph.MetaReparsePendingEnrichment].(bool); stale {
				sg.SuppressionCaveat = fmt.Sprintf("%d candidate usage(s) hidden pending re-verification; pass min_tier:\"text_matched\" to see them", suppressed)
			}
		}
	}
	if sg.UsageSummary == nil && tier == nil {
		if targets.direct == nil {
			sg.Caveat = graph.CaveatForZeroEdge(rebuildZeroCallerRows{seed: &graph.Node{}}, id)
		} else {
			sg.Caveat, err = w.rows.zeroCaveat(ctx, targets.direct)
			if err != nil {
				return nil, err
			}
		}
	} else if weak {
		sg.Caveat = graph.CaveatForWeakUsageEvidence()
	}
	if sg.Caveat == nil && tier == nil {
		n := 0
		err = w.rows.read.snapshot.VisitProfileAdjacencyContext(ctx, id, graph.DirectionBackward, nil, func(*graph.Edge) bool { return false }, func(e *graph.Edge, _ [16]byte) error {
			if e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeOverrides {
				n++
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		s.attachUsageCueForCount(ctx, sg, n)
	}
	return sg, w.err
}
