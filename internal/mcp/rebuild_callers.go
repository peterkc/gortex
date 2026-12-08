package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/query"
)

const rebuildCallersDynamicReason = "dynamic_boundaries needs source text; not available on the pinned snapshot"

func (s *Server) handleRebuildCallers(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead) (*mcp.CallToolResult, error) {
	target, err := req.RequireString("id")
	if err != nil {
		return mcp.NewToolResultError("id is required"), nil
	}
	resolved, refusal := s.resolveScope(ctx, req, IntentReach)
	if refusal != nil {
		return refusal, nil
	}
	opts := queryOptionsForResolvedScope(resolved)
	session, bound := s.sessionScopeOptions(ctx)
	if !read.allowsScopes(opts, session, bound) {
		return symbolNotFoundGuidance(target), nil
	}
	if err := requireRebuildCountCoverage(ctx, read); err != nil {
		return nil, err
	}
	if read.witness.Relations == nil || !read.witness.Relations.IsolationChecked {
		return nil, &store_pebble.ErrLinksNotAvailable{}
	}
	if err := read.snapshot.RequireEdgeGroups(graph.EdgeCalls, graph.EdgeMatches, graph.EdgeReferences); err != nil {
		return nil, err
	}
	walk := rebuildCallerRows{read: read, opts: opts, session: session, bound: bound}
	seed, candidates, err := walk.resolveTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if len(candidates) > 1 {
		return s.respondJSONOrTOON(ctx, req, map[string]any{
			"ambiguous": true, "tool": "get_callers", "name": target, "candidates": candidates,
			"hint": fmt.Sprintf("%q matches %d definitions; re-call get_callers with one of the candidate ids", target, len(candidates)),
		})
	}
	id := target
	if seed != nil {
		id = seed.ID
		if err := walk.checkDynamicBoundary(ctx, seed); err != nil {
			return nil, err
		}
	} else if !graph.IsBuiltinStub(id) {
		return symbolNotFoundGuidance(target), nil
	}
	walk.opts.ExcludeTests = req.GetBool("exclude_tests", false)
	opts.Depth, opts.Limit, opts.Detail = req.GetInt("depth", 2), req.GetInt("limit", 50), "brief"
	sg, err := query.GetStreamedCallers(ctx, id, seed, opts, walk.scan)
	if err != nil {
		return nil, err
	}
	if seed == nil && sg.TotalEdges == 0 {
		return symbolNotFoundGuidance(target), nil
	}
	minTier := req.GetString("min_tier", "")
	sg.FilterByMinTier(minTier)
	sg.FilterSpeculative(req.GetBool("include_speculative", false))
	if minTier == "" {
		sg.SuppressRedundantTextMatches()
		if seed != nil && sg.TextMatchedSuppressed > 0 {
			file, err := read.snapshot.GetNodeContext(ctx, seed.FilePath)
			if err != nil {
				return nil, err
			}
			if walk.owns(file) && file.Kind == graph.KindFile {
				if stale, _ := file.Meta[graph.MetaReparsePendingEnrichment].(bool); stale {
					sg.SuppressionCaveat = fmt.Sprintf("%d candidate usage(s) hidden pending re-verification; pass min_tier:\"text_matched\" to see them", sg.TextMatchedSuppressed)
				}
			}
		}
	}
	if seed != nil {
		if err := query.AttachOwnedNameOnlyCandidates(ctx, read.snapshot, read.checkout.RepoPrefix, seed, sg, minTier == graph.OriginTextMatched, walk.allowsSite); err != nil {
			return nil, err
		}
	}
	enrichSubGraphEdges(sg)
	if err := walk.annotate(ctx, sg, seed); err != nil {
		return nil, err
	}
	return s.returnRebuildCallers(ctx, req, read, resolved, sg)
}

type rebuildCallerRows struct {
	read    *rebuildRead
	opts    query.QueryOptions
	session query.QueryOptions
	bound   bool
}

func (r rebuildCallerRows) owns(n *graph.Node) bool {
	return n != nil && n.RepoPrefix == r.read.checkout.RepoPrefix && r.opts.ScopeAllows(n) && (!r.bound || r.session.ScopeAllows(n))
}

func (r rebuildCallerRows) allowsSite(n *graph.Node) bool {
	return r.owns(n) && (!r.opts.ExcludeTests || !graph.NodeIsTest(r.read.snapshot, n))
}

func rebuildCallersCheckLanguage(n *graph.Node) error {
	if strings.EqualFold(n.Language, "go") {
		return fmt.Errorf("go callers on the pilot pin: %w", errors.ErrUnsupported)
	}
	return nil
}

func (r rebuildCallerRows) resolveTarget(ctx context.Context, target string) (*graph.Node, []map[string]any, error) {
	for _, id := range r.read.symbolIDs(target) {
		n, err := r.read.snapshot.GetNodeContext(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		if r.owns(n) {
			return n, nil, rebuildCallersCheckLanguage(n)
		}
	}
	if strings.Contains(target, "::") {
		return nil, nil, nil
	}
	var seed *graph.Node
	var candidates []map[string]any
	appendCandidate := func(n *graph.Node) {
		candidates = append(candidates, map[string]any{"id": n.ID, "name": n.Name, "kind": string(n.Kind), "file_path": n.FilePath})
	}
	err := r.read.snapshot.VisitExactNameContext(ctx, target, func(n *graph.Node) error {
		if !r.owns(n) || !nodeIsDefinitionKind(n.Kind) {
			return nil
		}
		if err := rebuildCallersCheckLanguage(n); err != nil {
			return err
		}
		if seed == nil {
			seed = n
			return nil
		}
		if candidates == nil {
			appendCandidate(seed)
		}
		appendCandidate(n)
		return nil
	})
	return seed, candidates, err
}

func (r rebuildCallerRows) scan(ctx context.Context, id string, yield func(*graph.Edge, *graph.Node) error) (int, error) {
	snap := r.read.snapshot
	total := snap.InDegreeForNodes([]string{id})[id]
	err := snap.VisitProfileAdjacencyContext(ctx, id, graph.DirectionBackward, nil, nil, func(e *graph.Edge, _ [16]byte) error {
		switch e.Kind {
		case graph.EdgeCalls, graph.EdgeMatches, graph.EdgeReferences:
		default:
			return nil
		}
		n, err := r.read.snapshot.GetNodeContext(ctx, e.From)
		if err != nil {
			return err
		}
		if n == nil || n.ID != e.From {
			return fmt.Errorf("caller endpoint %q is not available on the pinned snapshot: %w", e.From, errors.ErrUnsupported)
		}
		if !r.allowsSite(n) {
			return nil
		}
		if err := rebuildCallersCheckLanguage(n); err != nil {
			return err
		}
		if graph.IsBuiltinStub(id) && !checkedRebuildCallerBuiltin(e, r.read.witness.PlatformCatalogRevision) {
			return fmt.Errorf("builtin call lacks checked link status: %w", errors.ErrUnsupported)
		}
		return yield(e, n)
	})
	return total, err
}

// Relations accepts both an exact web member and a legacy probable candidate.
// Replay the writer's selection rather than requiring exact catalog membership.
func checkedRebuildCallerBuiltin(e *graph.Edge, revision uint32) bool {
	status, valid := e.LinkStatus()
	if !valid {
		return false
	}
	language, tail, _ := strings.Cut(graph.StubRest(e.To), "::")
	if language == "js" || language == "ts" {
		_, name, ok := strings.Cut(tail, "::")
		if !ok {
			return false
		}
		hint, _ := e.BuiltinReceiverHint()
		entry, want := graph.LookupPlatformCall(revision, language, name, hint)
		return status == want && e.To == entry.ID(graph.StubRepoPrefix(e.To))
	}
	_, exact := graph.LookupPlatformBuiltin(revision, e.To)
	return exact
}

// Native's CallerBoundaries checks an initial bounded outgoing prefix. Its
// graph trigger must be detectable without reading the body that Native then
// scans. Read the same prefix on the pin, then let Native classify that prefix.
func (r rebuildCallerRows) checkDynamicBoundary(ctx context.Context, seed *graph.Node) error {
	p := rebuildCallerBoundaryRows{seed: seed, snapshot: r.read.snapshot}
	boundaries, _ := graph.CallerBoundariesContext(ctx, &p, []string{seed.ID}, 0)
	if err := errors.Join(ctx.Err(), p.err); err != nil {
		return err
	}
	if len(boundaries) > 0 {
		return fmt.Errorf("%w: %s", errors.ErrUnsupported, rebuildCallersDynamicReason)
	}
	return nil
}

// Keep only the prefix that graph.CallerBoundariesContext requests.
type rebuildCallerBoundaryRows struct {
	seed     *graph.Node
	snapshot *store_pebble.Snapshot
	err      error
}

func (r *rebuildCallerBoundaryRows) GetOutEdges(string) []*graph.Edge { return nil }

func (r *rebuildCallerBoundaryRows) GetNodesByIDs([]string) map[string]*graph.Node {
	return map[string]*graph.Node{r.seed.ID: r.seed}
}

func (r *rebuildCallerBoundaryRows) GetOutEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	rows := make(map[string][]*graph.Edge, len(ids))
	remaining := limit
	for _, id := range ids {
		truncated := false
		err := r.snapshot.ScanProfileAdjacencyContext(ctx, id, graph.DirectionForward, nil, func(*graph.Edge) bool { return false }, func(e *graph.Edge, _ [16]byte) (bool, error) {
			if remaining == 0 {
				truncated = true
				return false, nil
			}
			remaining--
			rows[id] = append(rows[id], e)
			return true, nil
		})
		if err != nil {
			r.err = err
			return nil, false, err
		}
		if truncated {
			return rows, true, nil
		}
	}
	return rows, false, nil
}

func (r rebuildCallerRows) annotate(ctx context.Context, sg *query.SubGraph, seed *graph.Node) error {
	var err error
	get := rebuildCallerNodeGetter(func(id string) *graph.Node {
		if err != nil {
			return nil
		}
		var n *graph.Node
		n, err = r.read.snapshot.GetNodeContext(ctx, id)
		if !r.owns(n) {
			return nil
		}
		return n
	})
	first := func(id string, dir graph.Direction, match func(*graph.Edge) bool) *graph.Edge {
		if err != nil {
			return nil
		}
		var found *graph.Edge
		readErr := r.read.snapshot.ScanProfileAdjacencyContext(ctx, id, dir, nil, nil, func(e *graph.Edge, _ [16]byte) (bool, error) {
			if dir == graph.DirectionBackward && e.Kind == graph.EdgeSpawns && get.GetNode(e.From) == nil {
				return err == nil, err
			}
			if match(e) {
				found = e
			}
			return found == nil && err == nil, err
		})
		err = errors.Join(err, readErr)
		return found
	}
	for _, n := range sg.Nodes {
		if n == seed || (seed != nil && n.ID == seed.ID) || n.Kind == graph.KindFile || n.Kind == graph.KindImport {
			continue
		}
		ann := graph.ClassifyConcurrencyByEdge(get, n.ID, first)
		if err != nil {
			return err
		}
		if ann.Any() {
			if sg.CallerNotes == nil {
				sg.CallerNotes = make(map[string]*graph.ConcurrencyAnnotation)
			}
			sg.CallerNotes[n.ID] = &ann
		}
	}
	if graph.WeakUsageEvidenceOnly(sg.Edges) {
		sg.Caveat = graph.CaveatForWeakUsageEvidence()
	} else if seed != nil && len(sg.Edges) == 0 && sg.TierFiltered == nil {
		sg.Caveat, err = r.zeroCaveat(ctx, seed)
	}
	return err
}

type rebuildCallerNodeGetter func(string) *graph.Node

func (g rebuildCallerNodeGetter) GetNode(id string) *graph.Node { return g(id) }

// The Native classifier only observes existence, not list size. Keep at most
// one strong, weak, import or structural witness plus the file import witness.
type rebuildZeroCallerRows struct {
	seed          *graph.Node
	in, out, file []*graph.Edge
	unbound       int
}

func (r rebuildZeroCallerRows) GetNode(id string) *graph.Node {
	if id == r.seed.ID {
		return r.seed
	}
	return nil
}

func (r rebuildZeroCallerRows) GetInEdges(id string) []*graph.Edge {
	if id == r.seed.ID {
		return r.in
	}
	return r.file
}

func (r rebuildZeroCallerRows) GetOutEdges(string) []*graph.Edge { return r.out }

func (r rebuildZeroCallerRows) InDegreeForNodes([]string) map[string]int {
	return map[string]int{"owned": r.unbound}
}

func (r rebuildCallerRows) zeroCaveat(ctx context.Context, seed *graph.Node) (*graph.ZeroEdgeCaveat, error) {
	snap := r.read.snapshot
	rows := rebuildZeroCallerRows{seed: seed}
	usage := graph.UsageInboundEdgeKinds()
	var weak, imports, other *graph.Edge
	err := snap.ScanProfileAdjacencyContext(ctx, seed.ID, graph.DirectionBackward, nil, nil, func(e *graph.Edge, _ [16]byte) (bool, error) {
		n, err := snap.GetNodeContext(ctx, e.From)
		if err != nil || !r.owns(n) {
			return err == nil, err
		}
		switch {
		case slices.Contains(usage, e.Kind):
			if !graph.IsWeakUsageEvidence(e) {
				rows.in = []*graph.Edge{e}
				return false, nil
			}
			weak = e
		case e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReExports:
			imports = e
		default:
			other = e
		}
		return true, nil
	})
	if err != nil || len(rows.in) > 0 {
		return nil, err
	}
	if snap.RequireEdgeGroups(graph.EdgeReads, graph.EdgeWrites) != nil {
		// Default stores counts for these rows but not provenance. Never
		// report a zero classification that depends on an unchecked tier.
		fan := snap.NodeFanCounts([]string{seed.ID}, []graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites}, nil)
		if len(fan) != 0 && fan[0].FanIn != 0 {
			return nil, snap.RequireEdgeGroups(graph.EdgeReads, graph.EdgeWrites)
		}
	}
	for _, e := range []*graph.Edge{weak, imports, other} {
		if e != nil {
			rows.in = append(rows.in, e)
		}
	}
	degrees := snap.NodeDegreeCounts([]string{seed.ID}, nil)
	if len(degrees) != 0 && degrees[0].OutCount+degrees[0].InCount > 0 {
		// Only existence matters for the structural witness, also when
		// its profile retains the degree but not the original row.
		rows.out = []*graph.Edge{{}}
	}
	if imports == nil && (seed.Language == "typescript" || seed.Language == "tsx" || seed.Language == "javascript" || seed.Language == "jsx") && seed.Meta["visibility"] == "public" && seed.FilePath != seed.ID && seed.FilePath != "" {
		err = snap.ScanProfileAdjacencyContext(ctx, seed.FilePath, graph.DirectionBackward, nil, func(*graph.Edge) bool { return false }, func(e *graph.Edge, _ [16]byte) (bool, error) {
			if e.Kind != graph.EdgeImports && e.Kind != graph.EdgeReExports {
				return true, nil
			}
			n, err := snap.GetNodeContext(ctx, e.From)
			if err != nil || !r.owns(n) {
				return err == nil, err
			}
			rows.file = []*graph.Edge{e}
			return false, nil
		})
		if err != nil {
			return nil, err
		}
	}
	if seed.Kind == graph.KindFunction || seed.Kind == graph.KindMethod {
		err = snap.VisitOwnedPlaceholderSites(ctx, r.read.checkout.RepoPrefix, graph.UnresolvedNameCandidateIDs(seed), func(_ *graph.Edge, n *graph.Node, _ bool) error {
			if r.owns(n) {
				rows.unbound = 1
			}
			return nil
		})
	}
	return graph.CaveatForZeroEdgeResolved(rows, seed.ID), errors.Join(err, snap.ReadError())
}
