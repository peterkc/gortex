package resolver

import (
	"maps"
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// metaNameOnlyWithheld records, on an edge the resolver left unresolved, the
// label a name-only binding would have given it (linking item 3 experiment).
const metaNameOnlyWithheld = "name_only_withheld"

// metaFnValueImport is the Go fn-value candidate's record of the import path
// its qualifier names (set by the Go capture).
const metaFnValueImport = "fn_value_import"

// withholdNameOnlyReference keeps a reference that only a name match would
// bind out of the graph: e stays on its unresolved:: placeholder and Meta
// records label. A read counts as a reference here because the resolver
// promotes a read that binds to a function or method to a reference, and the
// name-only fallbacks only ever pick functions and methods. Only Go callers
// are withheld: the accuracy measurement covers Go alone. Calls, other kinds
// and other languages bind as before; the result says whether e was withheld.
func withholdNameOnlyReference(e *graph.Edge, label string) bool {
	if e.Kind != graph.EdgeReferences && e.Kind != graph.EdgeReads || !strings.HasSuffix(e.FilePath, ".go") {
		return false
	}
	e.Meta = maps.Clone(e.Meta)
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	e.Meta[metaNameOnlyWithheld] = label
	return true
}

// sameRepoNodes reports whether the nodes a and b exist and share a
// repository prefix.
func sameRepoNodes(g graph.Store, a, b string) bool {
	na, nb := g.GetNode(a), g.GetNode(b)
	return na != nil && nb != nil && na.RepoPrefix == nb.RepoPrefix
}

// importEvidence answers whether a Go qualified value names the package that
// holds its target: the candidate records the import path its qualifier names
// (fn_value_import), the caller's file imports the target's directory (the
// closure the cross-package guard uses) and that directory's name is the
// import path's last element. Each file's closure is cached.
type importEvidence struct {
	r    *Resolver
	dirs map[string]map[string]struct{}
}

func newImportEvidence(g graph.Store) *importEvidence {
	return &importEvidence{r: &Resolver{graph: g}, dirs: map[string]map[string]struct{}{}}
}

// qualifierNames reports whether candidate's qualifier names the package of
// the node targetID. The caller's own package never counts.
func (ev *importEvidence) qualifierNames(candidate *graph.Edge, targetID string) bool {
	importPath, _ := candidate.Meta[metaFnValueImport].(string)
	callerFile := candidate.FilePath
	if importPath == "" || callerFile == "" {
		return false
	}
	target := ev.r.graph.GetNode(targetID)
	if target == nil || target.FilePath == "" {
		return false
	}
	targetDir := filePathDir(target.FilePath)
	if targetDir == filePathDir(callerFile) || path.Base(targetDir) != path.Base(importPath) {
		return false
	}
	dirs, ok := ev.dirs[callerFile]
	if !ok {
		dirs = ev.r.buildImportClosureForCallerFiles([]string{callerFile})[callerFile]
		ev.dirs[callerFile] = dirs
	}
	_, imported := dirs[targetDir]
	return imported
}
