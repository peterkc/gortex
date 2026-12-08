package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/search/rerank"
)

const (
	rebuildExploreRankHit  = "These matches are ranked over saved lexical symbol evidence in this scope. No source body or full relationship result is claimed. Continue the task."
	rebuildExploreRankMiss = "No ranked lexical symbols matched in this scope. This result covers only the saved lexical symbol corpus. Continue the task."
)

func (s *Server) rebuildExploreRankedNodes(ctx context.Context, read *rebuildRead, task, needle string, class rerank.QueryClass, limit int, matches bool) ([]*graph.Node, error) {
	owner := read.checkout.RepoPrefix
	fetch := exploreCandidateFetchLimit(limit, class)
	query, retrieval := needle, needle
	if class == rerank.QueryClassConcept {
		query = stripLeadingExploreDirective(query)
		retrieval = shapeExploreRetrievalQuery(task, query)
	}
	ranked, err := rebuildExploreLexicalHits(ctx, read.snapshot, owner, retrieval, fetch)
	if err != nil {
		return nil, err
	}
	if class == rerank.QueryClassConcept && retrieval == query {
		if terms := exploreConceptRecallTerms(query); hasExploreExpansionTerms(retrieval, terms) {
			expanded, err := rebuildExploreLexicalHits(ctx, read.snapshot, owner, strings.Join(terms, " "), fetch)
			if err != nil {
				return nil, err
			}
			ranked = limitExploreCandidates(mergeExploreCandidates(ranked, expanded, fetch), fetch*2)
		}
	}
	if len(ranked) == 0 {
		return nil, nil // Authoritative saved lexical miss. No wider retry.
	}
	g := &rebuildRankGraph{ctx: ctx, snapshot: read.snapshot, owner: owner, matches: matches}
	repo, project := s.sessionLocality(ctx)
	ids := make([]string, len(ranked))
	for i, candidate := range ranked {
		ids[i] = candidate.Node.ID
	}
	summaries, err := g.edgeSummaries(ids)
	if err != nil {
		return nil, err
	}
	rctx := &rerank.Context{Graph: g, EdgeSummaries: summaries, RepoPrefix: repo, ProjectID: project}
	rctx.BatchedCentrality = func(seeds, candidateIDs []string) rerank.CentralityResult {
		// Keep the Native walk, without consulting or filling the shared memo.
		snap, err := g.proximity(candidateIDs)
		if err = errors.Join(err, ctx.Err()); err != nil {
			g.err = err
			return rerank.CentralityResult{}
		}
		return rerank.CentralityResult{Scores: s.personalizedPageRankScoped(pprCacheScope{}, snap, seeds)}
	}
	weights := rerank.DefaultWeights()
	if native := read.engine.Rerank(); native != nil {
		weights = native.Weights()
	}
	// Native order and weights, restricted to D162's checked signals. Community
	// uses request locality only, never the analysis-backed cluster component.
	pipeline := rerank.New([]rerank.Signal{
		rerank.BM25Signal{}, rerank.FanInSignal{}, rerank.FanOutSignal{}, rerank.CommunitySignal{},
		rerank.MinHashSignal{}, rerank.APISignatureSignal{}, rerank.TypeSignatureSignal{},
		rerank.FileCoherenceSignal{}, rerank.PathPenaltySignal{}, rerank.DefinitionBiasSignal{},
		rerank.SourceBiasSignal{}, rerank.ProvenanceSignal{}, rerank.ProximitySignal{}, rerank.OverloadProminenceSignal{},
	}, weights)
	ranked = pipeline.Rerank(query, ranked, rctx)
	if err := errors.Join(g.err, ctx.Err(), read.snapshot.ReadError()); err != nil {
		return nil, err
	}
	if class == rerank.QueryClassConcept {
		ranked = rerankExploreConceptCoverage(query, ranked)
	}
	return rebuildSelectRankedExplore(query, class, ranked, limit), nil
}

func rebuildExploreLexicalHits(ctx context.Context, snap *store_pebble.Snapshot, owner, query string, limit int) ([]*rerank.Candidate, error) {
	hits, err := snap.SearchSymbolsCheckoutContext(ctx, query, owner, limit)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.NodeID)
	}
	rows, err := snap.GetNodesByIDsContext(ctx, ids)
	if err != nil {
		return nil, err
	}
	var candidates []*rerank.Candidate
	for rank, id := range ids {
		n := rows[id]
		if n == nil || n.ID != id || n.RepoPrefix != owner || !graph.IsAuditableRepoSourcePath(n.FilePath) {
			return nil, fmt.Errorf("saved search hit %q has no checked source node in its checkout", id)
		}
		if rebuildExploreSourceNode(n) {
			candidates = append(candidates, &rerank.Candidate{Node: n, TextRank: rank, VectorRank: -1})
		}
	}
	return candidates, nil
}

// No source/semantic lanes or localize-only reshuffling after ranking. Reuse
// the Native selection rules that need only the admitted lexical cohort.
func rebuildSelectRankedExplore(query string, class rerank.QueryClass, ranked []*rerank.Candidate, limit int) []*graph.Node {
	var prod, test []*rerank.Candidate
	for _, c := range ranked {
		if exploreLocalizationTestLaneCandidate(query, c) || !exploreCodeDefinitionKind(c.Node.Kind) {
			test = append(test, c)
		} else {
			prod = append(prod, c)
		}
	}
	prod = diversifyRepeatedExploreNames(prod, class)
	if exploreShouldDiversifyByFile(class) {
		nodes := make([]*graph.Node, len(prod))
		for i, c := range prod {
			nodes[i] = c.Node
		}
		_, prod = diversifyByFile(nodes, prod, defaultMaxPerFile)
	}
	prod, _ = reserveExploreConceptImplementation(query, class, prod, limit)
	prod = reserveExploreComponentConjunction(query, class, prod, limit)
	selected := selectFinalExploreCandidates(prod, test, limit)
	nodes := make([]*graph.Node, len(selected))
	for i, c := range selected {
		nodes[i] = c.Node
	}
	return nodes
}

// Only these checked batch reads and generated-peer probes are exposed to the
// Native ranker. No embedded store or live graph can supply a fallback.
type rebuildRankGraph struct {
	graph.Reader
	ctx      context.Context
	snapshot *store_pebble.Snapshot
	owner    string
	matches  bool
	err      error
	work     *rebuildRankWork
}

func (g *rebuildRankGraph) GetNodesByIDs(ids []string) map[string]*graph.Node {
	if g.err != nil || g.ctx.Err() != nil {
		return nil
	}
	if g.work != nil {
		g.work.hydrations += len(ids)
	}
	var nodes map[string]*graph.Node
	nodes, g.err = g.snapshot.GetNodesByIDsContext(g.ctx, ids)
	for id, n := range nodes {
		if n.ID != id {
			g.err = fmt.Errorf("saved rank endpoint %q differs from its key", id)
			return nil
		}
		if n.RepoPrefix != g.owner || (g.owner == "" && !graph.IsAuditableRepoSourcePath(n.FilePath)) {
			delete(nodes, id)
		}
	}
	return nodes
}

func (g *rebuildRankGraph) GetFileNodes(path string) []*graph.Node {
	if g.err != nil || g.ctx.Err() != nil {
		return nil
	}
	for n := range g.snapshot.NodesLightInScopeSeq([]string{g.owner}, []string{path}) {
		return []*graph.Node{n} // Path penalty asks only for existence.
	}
	return nil
}

// rebuildRankWork is request-local. The fixture distinguishes cheap owner
// probes from full node hydration and physical rows from retained CSR edges.
type rebuildRankWork struct {
	rows       store_pebble.ProfileAdjacencyWork
	probes     int
	hydrations int
}

func (g *rebuildRankGraph) owns(id string) (bool, error) {
	if g.work != nil {
		g.work.probes++
	}
	n, err := g.snapshot.GetNodeLightContext(g.ctx, id)
	return n != nil && n.RepoPrefix == g.owner && (g.owner != "" || graph.IsAuditableRepoSourcePath(n.FilePath)), err
}

func (g *rebuildRankGraph) visit(id string, dir graph.Direction, wantMeta func(*graph.Edge) bool, yield func(*graph.Edge, [16]byte) error) error {
	var work *store_pebble.ProfileAdjacencyWork
	if g.work != nil {
		work = &g.work.rows
	}
	return g.snapshot.VisitProfileAdjacencyContext(g.ctx, id, dir, work, wantMeta, func(e *graph.Edge, key [16]byte) error {
		_, cross := graph.BaseKindForCrossRepo(e.Kind)
		if !cross && !e.CrossRepo && (g.matches || e.Kind != graph.EdgeMatches) {
			return yield(e, key)
		}
		return nil
	})
}

func (g *rebuildRankGraph) edgeSummaries(ids []string) (map[string]rerank.EdgeSummary, error) {
	candidates := make(map[string]bool, len(ids))
	for _, id := range ids {
		candidates[id] = true
	}
	out := make(map[string]rerank.EdgeSummary, len(ids))
	for _, id := range ids {
		if _, seen := out[id]; seen {
			continue
		}
		var summary rerank.EdgeSummary
		ok, err := g.owns(id)
		if err != nil {
			return nil, err
		}
		if ok {
			for _, dir := range []graph.Direction{graph.DirectionForward, graph.DirectionBackward} {
				forward := dir == graph.DirectionForward
				peer := func(e *graph.Edge) string {
					if forward {
						return e.To
					}
					return e.From
				}
				wantMeta := func(e *graph.Edge) bool {
					return e.Kind == graph.EdgeSimilarTo && candidates[peer(e)] ||
						!forward && isRankProximityEdge(e) && e.Origin == ""
				}
				if err := g.visit(id, dir, wantMeta, func(e *graph.Edge, _ [16]byte) error {
					other := peer(e)
					owned, err := g.owns(other)
					if err != nil || !owned {
						return err
					}
					if forward {
						summary.AddOut(e, candidates[other])
					} else {
						summary.AddIn(e, candidates[other])
					}
					return nil
				}); err != nil {
					return nil, err
				}
			}
		}
		out[id] = summary
	}
	return out, nil
}

func isRankProximityEdge(e *graph.Edge) bool {
	return e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeReferences
}

func (g *rebuildRankGraph) proximity(ids []string) (*analysis.AdjacencySnapshot, error) {
	return analysis.BuildStreamedAdjacencySnapshot(ids, proximityAdjacencyDepth, rerankBoundedMaxNodes, rerankBoundedMaxEdges, g.owns,
		func(from string, yield func(analysis.StreamedAdjacencyEdge) error) error {
			return g.visit(from, graph.DirectionForward, func(e *graph.Edge) bool {
				return isRankProximityEdge(e) && e.Origin == ""
			}, func(e *graph.Edge, identity [16]byte) error {
				if !isRankProximityEdge(e) {
					return nil
				}
				return yield(analysis.StreamedAdjacencyEdge{To: e.To, Kind: e.Kind, Weight: graph.ProvenanceWeight(e), Line: e.Line, Identity: identity})
			})
		})
}
