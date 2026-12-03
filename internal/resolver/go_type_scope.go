package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// goBareTypeScope limits bare Go type and capture lookups to the declaring
// package. Qualified uses are scoped by the caller file's imports; bare
// dot imports retain the legacy resolution path.
func (r *Resolver) goBareTypeScope(e *graph.Edge, name string, candidates []*graph.Node) []*graph.Node {
	if len(candidates) == 0 || !strings.HasSuffix(e.FilePath, ".go") {
		return candidates
	}
	if qualifier, _ := e.Meta[graph.MetaGoTypeQualifier].(string); qualifier != "" {
		return r.goQualifiedTypeScope(e, qualifier, candidates)
	}
	if isGoBuiltinName(name) {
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

// goQualifiedTypeScope uses immutable import nodes, not mutable import-edge
// targets. The import edges may still be pending in the same resolver page.
func (r *Resolver) goQualifiedTypeScope(e *graph.Edge, qualifier string, candidates []*graph.Node) []*graph.Node {
	repo := r.callerRepoPrefix(e)
	prefix := e.FilePath + "::import::"
	imports := r.callerOutEdges(e.FilePath)
	var scoped []*graph.Node
	for _, candidate := range candidates {
		if candidate.Language != "go" || candidate.RepoPrefix != repo {
			continue
		}
		dir := r.dirFor(candidate.FilePath)
		if repo != "" {
			dir = strings.TrimPrefix(dir, repo+"/")
			if dir == repo {
				dir = "."
			}
		}
		for _, ed := range imports {
			importPath, ok := strings.CutPrefix(ed.To, prefix)
			if ed.Kind != graph.EdgeContains || !ok || !goTypeImportDirMatches(r.goModules[repo], dir, importPath) {
				continue
			}
			node := r.cachedGetNode(ed.To)
			if node == nil || node.Kind != graph.KindImport {
				continue
			}
			alias, _ := node.Meta["alias"].(string)
			if alias == qualifier || (alias == "" && goAliasPackageName(r.cachedGetNode(candidate.FilePath)) == qualifier) {
				scoped = append(scoped, candidate)
				break
			}
		}
	}
	return scoped
}

// With module identity, a bare directory suffix is not proof of ownership:
// a local time directory does not implement the standard library's time.
func goTypeImportDirMatches(module, dir, importPath string) bool {
	if dir == "vendor/"+importPath || strings.HasSuffix(dir, "/vendor/"+importPath) {
		return true
	}
	if module != "" {
		return (dir == "." && importPath == module) || importPath == module+"/"+dir
	}
	return dir != "." && dirMatchesImport(dir, importPath)
}
