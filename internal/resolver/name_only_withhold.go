package resolver

import (
	"maps"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// metaNameOnlyWithheld records, on an edge the resolver left unresolved, the
// label a name-only binding would have given it (linking item 3 experiment).
const metaNameOnlyWithheld = "name_only_withheld"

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
