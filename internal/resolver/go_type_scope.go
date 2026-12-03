package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// goBareTypeScope limits bare Go type and capture lookups to the declaring
// package. Qualified uses and dot imports retain the legacy resolution path.
func (r *Resolver) goBareTypeScope(e *graph.Edge, name string, candidates []*graph.Node) []*graph.Node {
	if len(candidates) == 0 || !strings.HasSuffix(e.FilePath, ".go") || e.Meta[graph.MetaGoTypeQualifier] != nil || isGoBuiltinName(name) {
		return candidates
	}
	// The source file's package clause distinguishes an external test package
	// from the package under test, even though both occupy the same directory.
	file := r.cachedGetNode(e.FilePath)
	if file != nil && file.Meta[graph.MetaGoDotImport] == true {
		return candidates
	}
	pkg := goAliasPackageName(file)
	dir := r.dirFor(e.FilePath)
	var scoped []*graph.Node
	for _, candidate := range candidates {
		if candidate.Language != "go" || r.dirFor(candidate.FilePath) != dir {
			continue
		}
		if candidate.FilePath == e.FilePath || (pkg != "" && goAliasPackageName(r.cachedGetNode(candidate.FilePath)) == pkg) {
			scoped = append(scoped, candidate)
		}
	}
	return scoped
}
