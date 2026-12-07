package resolver

import (
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func (r *Resolver) resolveGoLocalCallAlias(e *graph.Edge, stats *ResolveStats) {
	name, _ := e.Meta[graph.MetaGoLocalCallAlias].(string)
	if name == "" {
		stats.Unresolved++
		return
	}
	pkg := goAliasPackageName(r.cachedGetNode(e.FilePath))
	var picked *graph.Node
	if pkg != "" {
		for _, c := range r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e) {
			if c.Kind != graph.KindFunction || c.Language != "go" || path.Dir(c.FilePath) != path.Dir(e.FilePath) ||
				(strings.HasSuffix(c.FilePath, "_test.go") && !strings.HasSuffix(e.FilePath, "_test.go")) {
				continue
			}
			if goAliasPackageName(r.cachedGetNode(c.FilePath)) != pkg {
				continue
			}
			if picked != nil {
				stats.Unresolved++
				return
			}
			picked = c
		}
	}
	if picked == nil {
		stats.Unresolved++
		return
	}
	e.To, e.Origin, e.Confidence = picked.ID, graph.OriginASTResolved, 0.92
	stats.Resolved++
}

func goAliasPackageName(file *graph.Node) string {
	if file == nil {
		return ""
	}
	name, _ := file.Meta[graph.MetaGoPackageName].(string)
	return name
}
