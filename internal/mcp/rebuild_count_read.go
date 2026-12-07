package mcp

import (
	"context"
	"errors"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/query"
)

const rebuildCountCrossRepoCoverage = "cross-repository links not included (deferred to b4)"

func rebuildAnalyzeCounts(kind string) bool {
	switch kind {
	case "connectivity_health", "wcc", "kcore", "edge_audit":
		return true
	default:
		return false
	}
}

func requireRebuildCountCoverage(ctx context.Context, read *rebuildRead) error {
	snap := read.snapshot
	if err := snap.RequireStage(store_pebble.StageRelations); err != nil {
		return err
	}
	if err := snap.RequireRelationCoverageContext(ctx, nil, nil); err != nil {
		return err
	}
	if err := snap.RequireStage(store_pebble.StageContracts); err != nil {
		return err
	}
	owner := read.checkout.RepoPrefix
	_, err := snap.ContractCoverageContext(ctx, contracts.ReadScope{RepoPrefixes: []string{owner}}, true)
	return err
}

func (s *Server) prepareRebuildCounts(ctx context.Context, read *rebuildRead, opts query.QueryOptions, kinds ...graph.NodeKind) error {
	if err := requireRebuildCountCoverage(ctx, read); err != nil {
		return err
	}
	if err := read.snapshot.RequireNodeGroups(kinds...); err != nil {
		return err
	}
	return s.loadRebuildCountGraph(ctx, read, opts)
}

func (s *Server) loadRebuildCountGraph(ctx context.Context, read *rebuildRead, opts query.QueryOptions) error {
	snap, owner := read.snapshot, read.checkout.RepoPrefix
	if s.rebuildWorkspaceHasOtherRepo(read.checkout) {
		read.partial, read.coverage = true, rebuildCountCrossRepoCoverage
	}
	g := &rebuildCountGraph{Reader: snap, ctx: ctx, byID: make(map[string]*graph.Node)}
	session, bound := s.sessionScopeOptions(ctx)
	if rebuildFileScopeAllows(opts, read.checkout) && (!bound || rebuildFileScopeAllows(session, read.checkout)) {
		for n := range snap.NodesLightInScopeSeq([]string{owner}, nil) {
			if err := ctx.Err(); err != nil {
				return err
			}
			g.nodes = append(g.nodes, n)
			g.byID[n.ID] = n
		}
	}
	read.counts = g
	return errors.Join(ctx.Err(), snap.ReadError())
}

func (s *Server) rebuildWorkspaceHasOtherRepo(lease RebuildSnapshotPin) bool {
	for repo := range s.multiIndexer.ReposInWorkspace(lease.WorkspaceID) {
		if repo != lease.RepoPrefix {
			return true
		}
	}
	return false
}

// rebuildCountGraph admits nodes and incident edges before the native count
// and topology algorithms run. The embedded reader is the same pinned snapshot.
type rebuildCountGraph struct {
	graph.Reader
	ctx   context.Context
	nodes []*graph.Node
	byID  map[string]*graph.Node
}

func (g *rebuildCountGraph) AllNodes() []*graph.Node { return g.nodes }

func (g *rebuildCountGraph) GetNodesByIDs(ids []string) map[string]*graph.Node {
	out := make(map[string]*graph.Node, len(ids))
	for _, id := range ids {
		if n := g.byID[id]; n != nil {
			out[id] = n
		}
	}
	return out
}

// AllEdges keeps only the pinned reader edges admitted by this scope.
func (g *rebuildCountGraph) AllEdges() []*graph.Edge {
	if len(g.nodes) == 0 {
		return nil
	}
	return g.keepEdges(g.Reader.AllEdges())
}

func (g *rebuildCountGraph) GetInEdges(id string) []*graph.Edge {
	return g.keepEdges(g.Reader.GetInEdges(id))
}

func (g *rebuildCountGraph) GetOutEdges(id string) []*graph.Edge {
	return g.keepEdges(g.Reader.GetOutEdges(id))
}

func (g *rebuildCountGraph) keepEdges(edges []*graph.Edge) []*graph.Edge {
	kept := edges[:0]
	for _, e := range edges {
		if g.ctx.Err() != nil {
			return nil
		}
		if _, cross := graph.BaseKindForCrossRepo(e.Kind); cross || e.CrossRepo {
			continue
		}
		from, to := g.byID[e.From] != nil, g.byID[e.To] != nil
		// A checked node-free endpoint belongs to its incident leased node,
		// but an existing foreign endpoint must never enter the count.
		if (from && to) || (from && g.GetNode(e.To) == nil) || (to && g.GetNode(e.From) == nil) {
			kept = append(kept, e)
		}
	}
	return kept
}

func (g *rebuildCountGraph) Stats() graph.GraphStats {
	// Count all admitted incident edges, including node-free sources a walk
	// from the admitted nodes would miss. The wrapper scans only this
	// checkout's pinned head, not other workspace heads.
	stats := graph.GraphStats{
		TotalNodes: len(g.nodes),
		TotalEdges: len(g.AllEdges()),
		ByKind:     make(map[string]int),
		ByLanguage: make(map[string]int),
	}
	for _, n := range g.nodes {
		stats.ByKind[string(n.Kind)]++
		if n.Language != "" {
			stats.ByLanguage[n.Language]++
		}
	}
	return stats
}
