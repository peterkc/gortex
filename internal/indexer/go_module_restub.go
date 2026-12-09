package indexer

import (
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// qualifyLocalGoRestubs checks for the root identity the save probe needs to
// find them. Read the repository root once per restub pass, and only if
// a surviving edge carries a local Go selector. Without a known root,
// keep the qualifier rather than assuming the repository has no module.
func (idx *Indexer) qualifyLocalGoRestubs() func() bool {
	return sync.OnceValue(func() bool { return idx.rootPath == "" || len(idx.ownGoModules()) != 0 })
}

func goModuleRestubTarget(e *graph.Edge, fallback string, qualifyLocalGo func() bool) string {
	if spec, ok := e.Meta["go_import"].(string); ok && spec != "" && e.CrossRepo && strings.HasSuffix(e.FilePath, ".go") {
		return graph.UnresolvedMarker + "extern::" + spec
	}
	if !e.CrossRepo && strings.HasSuffix(e.FilePath, ".go") {
		target, _ := e.Meta["go_extern_target"].(string)
		if strings.HasPrefix(target, graph.UnresolvedMarker+"extern::") && (qualifyLocalGo == nil || qualifyLocalGo()) {
			return target
		}
	}
	return fallback
}

// Park only module-bound incoming references from surviving callers before a
// whole provider replacement/removal. Eviction otherwise deletes these edges.
func restubGoModuleRepoIncoming(g graph.Store, repo string) []graph.EdgeIdentity {
	if repo == "" || len(graph.ReadRepoFilePaths(g, repo, "", []string{"go"}, nil)) == 0 {
		return nil // persisted Go files survive missing manifests and offline checkouts
	}
	var parked []graph.EdgeIdentity
	var ids []string
	flush := func() {
		var batch []graph.EdgeReindex
		for _, incoming := range g.GetInEdgesByNodeIDs(ids) {
			for _, e := range incoming {
				if !graph.IsResolvableRefEdge(e.Kind) || graph.RepoPrefixOfID(e.From) == repo {
					continue
				}
				stub := goModuleRestubTarget(e, "", nil)
				if stub == "" {
					continue
				}
				oldTo := e.To
				graph.StashRestubProvenance(e)
				e.To = stub
				e.CrossRepo, e.ConfidenceLabel = false, ""
				batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
				parked = append(parked, graph.EdgeIdentityFor(e))
			}
		}
		g.ReindexEdges(batch)
		ids = ids[:0]
	}
	for n := range graph.RepoNodeIdentitiesSeq(g, []string{repo}, graph.KindFunction, graph.KindType, graph.KindInterface) {
		ids = append(ids, n.ID)
		if len(ids) == 512 {
			flush()
		}
	}
	if len(ids) > 0 {
		flush()
	}
	return parked
}
