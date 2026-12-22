package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

const (
	rebuildExploreRingInstruction = "These are provisional declaration matches with direct relationship evidence. No ranked result is claimed. Continue the task."
	rebuildExploreHitInstruction  = "These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task."
	rebuildExploreMissInstruction = "No matching source declarations in this scope. This is not a ranked or relationship result. Continue the task."
)

func (s *Server) handleRebuildExplore(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead, task string) (*mcp.CallToolResult, error) {
	stage := store_pebble.StageFileGraph
	if read.exploreRelationsRequired {
		stage = store_pebble.StageRelations
	}
	if err := read.snapshot.RequireStage(stage); err != nil {
		return nil, err
	}
	resolved, refusal := s.rebuildAdmittedScope(ctx, req, IntentLocate)
	if refusal != nil {
		return refusal, nil
	}
	if classifyExploreArtifactIntent(task).active {
		return nil, fmt.Errorf("pinned Explore artifact or content evidence: %w", errors.ErrUnsupported)
	}
	needle := shapeExploreQuery(task)
	class := exploreQueryClass(needle)
	ranked := read.exploreRankRequired || read.witness.Stage == store_pebble.StageSearch && class == rerank.QueryClassConcept
	switch class {
	case rerank.QueryClassSymbol:
		if !sourceDeclarationQueryText(needle) || strings.ContainsAny(needle, ".:") {
			return nil, fmt.Errorf("pinned Explore declaration query shape: %w", errors.ErrUnsupported)
		}
	case rerank.QueryClassConcept:
		// Before Search an ordinary concept task stays on the declaration arm.
	default:
		return nil, fmt.Errorf("pinned Explore declaration query shape: %w", errors.ErrUnsupported)
	}
	read.partial = true
	opts := read.storedReadScope(queryOptionsForResolvedScope(resolved))
	session, bound := s.sessionScopeOptions(ctx)
	session = read.storedReadScope(session)
	allowed := rebuildFileScopeAllows(opts, read.checkout) && (!bound || rebuildFileScopeAllows(session, read.checkout))
	if allowed && read.checkout.RepoPrefix != "" {
		opts.RepoAllow = map[string]bool{read.checkout.RepoPrefix: true}
	}
	opts.SearchNodeFilter = func(n *graph.Node) bool {
		return (n.RepoPrefix == "") == (read.checkout.RepoPrefix == "") && rebuildExploreSourceNode(n)
	}
	limit := clampInt(req.GetInt("max_symbols", exploreDefaultMaxSymbols), 1, exploreMaxMaxSymbols)
	var nodes []*graph.Node
	var targets []exploreTarget
	if ranked {
		if read.witness.Relations == nil || !read.witness.Relations.IsolationChecked {
			return nil, &store_pebble.ErrLinksNotAvailable{}
		}
		if err := read.snapshot.RequireRelationCoverageContext(ctx, nil, nil); err != nil {
			return nil, err
		}
		matches, err := read.exploreMatchesAvailable(ctx)
		if err != nil {
			return nil, err
		}
		if allowed {
			nodes, err = s.rebuildExploreRankedNodes(ctx, read, task, needle, class, limit, matches)
			if err != nil {
				return nil, err
			}
			targets, err = read.exploreRings(ctx, opts, nodes, matches)
			if err != nil {
				return nil, err
			}
		}
	} else {
		if class == rerank.QueryClassSymbol && allowed {
			var err error
			nodes, _, err = nameOnlySymbolCandidates(ctx, read.snapshot, needle, limit, opts)
			if err != nil {
				return nil, err
			}
		}
		if read.exploreRelationsRequired || (len(nodes) > 0 && read.witness.Stage != store_pebble.StageFileGraph) {
			var missing *store_pebble.ErrLinksNotAvailable
			err := read.snapshot.RequireRelationCoverageContext(ctx, nil, nil)
			switch {
			case errors.As(err, &missing) && !read.exploreRelationsRequired:
				read.coverage = missing.Error()
			case err != nil:
				return nil, err
			default:
				matches, err := read.exploreMatchesAvailable(ctx)
				if err != nil {
					return nil, err
				}
				targets, err = read.exploreRings(ctx, opts, nodes, matches)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if err := errors.Join(ctx.Err(), read.snapshot.ReadError()); err != nil {
		return nil, err
	}
	if read.selectedSearch() {
		nodes = s.projectSearchRows(ctx, nodes)
		for i := range targets {
			targets[i].callers = s.projectSearchRows(ctx, targets[i].callers)
			targets[i].callees = s.projectSearchRows(ctx, targets[i].callees)
		}
	}
	instruction, heading := rebuildExploreHitInstruction, "DECLARATION-ONLY"
	scope := "declarations"
	if ranked {
		instruction, heading, scope = rebuildExploreRankHit, "RANKED LEXICAL LOCALIZATION", "ranked_lexical"
		if len(nodes) == 0 {
			instruction = rebuildExploreRankMiss
		}
	} else if len(nodes) == 0 {
		instruction = rebuildExploreMissInstruction
	} else if slices.ContainsFunc(targets, func(t exploreTarget) bool { return len(t.callers)+len(t.callees) != 0 }) {
		instruction, heading = rebuildExploreRingInstruction, "DECLARATIONS AND DIRECT RELATIONS"
	}
	if !req.GetBool("localize", false) {
		var body strings.Builder
		fmt.Fprintf(&body, "EXPLORE — %s\n\n%s\n%s", truncateOneLine(task, 200), heading, instruction)
		for i, n := range nodes {
			sep := "\n"
			if i == 0 {
				sep = "\n\n"
			}
			fmt.Fprintf(&body, "%s%d. %s  %s  ·  %s  ·  id: %s", sep, i+1, n.Name, n.Kind, nodeLoc(n), n.ID)
			if len(targets) != 0 {
				if callers := targets[i].callers; len(callers) != 0 {
					fmt.Fprintf(&body, "\n   ^ callers: %s", joinNeighbors(callers))
				}
				if callees := targets[i].callees; len(callees) != 0 {
					fmt.Fprintf(&body, "\n   v calls:   %s", joinNeighbors(callees))
				}
			}
			if sig := compactLocalizationField(n.RetrievalMetadata().Signature, localizationMaxSignatureRunes); sig != "" {
				fmt.Fprintf(&body, "\n```%s\n%s\n```", fenceLang(n.Language), sig)
			}
		}
		return mcp.NewToolResultText(body.String()), nil
	}

	completion := newLocalizationAdvisoryCompletion()
	completion.Instruction = instruction
	envelope := localizationExploreEnvelope{
		Completion: completion,
		Files:      make([]string, 0, len(nodes)),
		Symbols:    make([]string, 0, len(nodes)),
		Evidence:   make([]localizationEvidence, 0, len(nodes)),
	}
	for i, n := range nodes {
		meta := n.RetrievalMetadata()
		path := nodeDisplayPath(n)
		envelope.Files = append(envelope.Files, path)
		envelope.Symbols = append(envelope.Symbols, n.ID)
		evidence := localizationEvidence{
			Rank: i + 1, ID: n.ID, Name: compactLocalizationField(n.Name, localizationMaxNameRunes),
			Kind: string(n.Kind), File: path, Line: n.StartLine, EndLine: n.EndLine,
			QualName:  compactLocalizationField(meta.QualName, localizationMaxQualNameRunes),
			Signature: compactLocalizationField(meta.Signature, localizationMaxSignatureRunes),
		}
		if len(targets) != 0 {
			evidence.Callers = boundedLocalizationNeighborIDs(targets[i].callers, localizationMaxNeighborIDs)
			evidence.Callees = boundedLocalizationNeighborIDs(targets[i].callees, localizationMaxNeighborIDs)
		}
		envelope.Evidence = append(envelope.Evidence, evidence)
	}
	body, err := json.Marshal(struct {
		localizationExploreEnvelope
		Scope string `json:"scope"`
	}{envelope, scope})
	if err != nil {
		return nil, err
	}
	s.localizationFor(ctx).keepOpenForTask(task)
	return attachLocalizationHostEnvelope(mcp.NewToolResultText(string(body)), completion, nil), nil
}

func rebuildExploreSourceNode(n *graph.Node) bool {
	if n.FilePath == "" || !exploreLocalizableKind(n.Kind) {
		return false
	}
	switch n.Kind {
	case graph.KindContract, graph.KindContractBridge, graph.KindConfigKey:
		return false
	default:
		return true
	}
}

func (read *rebuildRead) exploreMatchesAvailable(ctx context.Context) (bool, error) {
	if err := read.snapshot.RequireStage(store_pebble.StageContracts); err != nil {
		var pending *store_pebble.ErrStagePending
		if errors.As(err, &pending) {
			return false, nil
		}
		return false, err
	}
	_, err := read.snapshot.ContractCoverageContext(ctx, contracts.ReadScope{RepoPrefixes: []string{read.checkout.RepoPrefix}}, true)
	if errors.Is(err, contracts.ErrContractCoverageIncomplete) && !read.exploreRelationsRequired {
		read.coverage = contracts.ErrContractCoverageIncomplete.Error()
		return false, nil
	}
	return err == nil, err
}

// exploreRings adds only evidence from stages and coverage this request has checked.
func (read *rebuildRead) exploreRings(ctx context.Context, opts query.QueryOptions, nodes []*graph.Node, matches bool) ([]exploreTarget, error) {
	incoming := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences}
	outgoing := []graph.EdgeKind{graph.EdgeCalls}
	if matches {
		incoming = append(incoming, graph.EdgeMatches)
		outgoing = append(outgoing, graph.EdgeMatches)
	}
	targets := make([]exploreTarget, len(nodes))
	for i, n := range nodes {
		callers, err := read.exploreRing(ctx, opts, n.ID, graph.DirectionBackward, incoming)
		if err != nil {
			return nil, err
		}
		callees, err := read.exploreRing(ctx, opts, n.ID, graph.DirectionForward, outgoing)
		if err != nil {
			return nil, err
		}
		targets[i] = exploreTarget{callers: callers, callees: callees}
	}
	return targets, nil
}

func (read *rebuildRead) exploreRing(ctx context.Context, opts query.QueryOptions, seed string, dir graph.Direction, kinds []graph.EdgeKind) ([]*graph.Node, error) {
	// The native walk limit includes the seed. Keep only that bounded set of
	// distinct neighbours in native edge-priority order, then project the ring.
	const limit = exploreRingCap*3 - 1
	best := make([]graph.FrontierHop, 0, limit+1)
	before := func(a, b graph.FrontierHop) bool {
		pair := []*graph.Edge{b.Edge, a.Edge}
		query.SortEdgesForPage(pair)
		return pair[0] == a.Edge
	}
	err := read.snapshot.VisitFrontier(ctx, seed, dir, kinds, func(h graph.FrontierHop) {
		n := h.Neighbor
		if n.ID == seed || graph.IsUnresolvedTarget(n.ID) || strings.HasPrefix(n.ID, "external::") ||
			n.RepoPrefix != read.checkout.RepoPrefix || !opts.ScopeAllows(n) {
			return
		}
		// Keep the first edge under the native comparator for a repeated endpoint.
		if i := slices.IndexFunc(best, func(p graph.FrontierHop) bool { return p.Neighbor.ID == n.ID }); i >= 0 {
			if !before(h, best[i]) {
				return
			}
			best = slices.Delete(best, i, i+1)
		}
		i := sort.Search(len(best), func(i int) bool { return before(h, best[i]) })
		if i < limit {
			best = slices.Insert(best, i, h)
			if len(best) > limit {
				best[limit] = graph.FrontierHop{}
				best = best[:limit]
			}
		}
	})
	if err != nil {
		return nil, err
	}
	nodes := make([]*graph.Node, 0, len(best))
	for _, h := range best {
		if opts.SearchNodeFilter(h.Neighbor) {
			nodes = append(nodes, h.Neighbor)
		}
	}
	return ringNeighbors(nodes, seed, exploreRingCap), nil
}
