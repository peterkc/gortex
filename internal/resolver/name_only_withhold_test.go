package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// nameOnlyGraph is a caller in pkgA whose file imports pkgB. pkgB holds the
// only declaration named target, so a bare-name use in pkgA can bind to it
// only by name (Go needs a qualifier to reach pkgB): the text_matched tier.
func nameOnlyGraph(target string, kind graph.NodeKind) *graph.Graph {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "pkgA/a.go", Kind: graph.KindFile, FilePath: "pkgA/a.go", Language: "go", RepoPrefix: "r"})
	g.AddNode(&graph.Node{ID: "pkgA/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "pkgA/a.go", Language: "go", RepoPrefix: "r"})
	g.AddNode(&graph.Node{ID: "pkgB/b.go", Kind: graph.KindFile, FilePath: "pkgB/b.go", Language: "go", RepoPrefix: "r"})
	node := &graph.Node{ID: "pkgB/b.go::" + target, Kind: kind, Name: target, FilePath: "pkgB/b.go", Language: "go", RepoPrefix: "r"}
	if kind == graph.KindMethod {
		node.ID = "pkgB/b.go::T." + target
		node.Meta = map[string]any{"receiver": "T"}
	}
	g.AddNode(node)
	g.AddEdge(&graph.Edge{From: "pkgA/a.go", To: "unresolved::import::pkgB", Kind: graph.EdgeImports, FilePath: "pkgA/a.go", Line: 1})
	return g
}

// text_matched, free function: a bare read that only a name match binds stays
// unresolved (and is not promoted to a reference); Meta records the label.
func TestNameOnlyWithhold_TextMatchedFunctionRead(t *testing.T) {
	g := nameOnlyGraph("helper", graph.KindFunction)
	read := &graph.Edge{From: "pkgA/a.go::Caller", To: "unresolved::helper", Kind: graph.EdgeReads, FilePath: "pkgA/a.go", Line: 5}
	g.AddEdge(read)

	New(g).ResolveAll()

	assert.Equal(t, "unresolved::helper", read.To)
	assert.Equal(t, graph.EdgeReads, read.Kind)
	assert.Equal(t, graph.OriginTextMatched, read.Meta[metaNameOnlyWithheld])
	assert.Empty(t, g.GetInEdges("pkgB/b.go::helper"))
}

// text_matched, method value: `x.run` passed as a value, with a receiver type
// that names no graph type and two reachable methods named run, binds only by
// name; it stays unresolved with the label in Meta.
func TestNameOnlyWithhold_TextMatchedMethodValueRead(t *testing.T) {
	g := nameOnlyGraph("run", graph.KindMethod)
	g.AddNode(&graph.Node{ID: "pkgB/b.go::U.run", Kind: graph.KindMethod, Name: "run", FilePath: "pkgB/b.go", Language: "go", RepoPrefix: "r", Meta: map[string]any{"receiver": "U"}})
	read := &graph.Edge{
		From: "pkgA/a.go::Caller", To: "unresolved::*.run", Kind: graph.EdgeReads,
		FilePath: "pkgA/a.go", Line: 6, Meta: map[string]any{"receiver_type": "Unknown"},
	}
	g.AddEdge(read)

	New(g).ResolveAll()

	assert.Equal(t, "unresolved::*.run", read.To)
	assert.Equal(t, graph.EdgeReads, read.Kind)
	assert.Equal(t, graph.OriginTextMatched, read.Meta[metaNameOnlyWithheld])
	assert.Empty(t, g.GetInEdges("pkgB/b.go::T.run"))
	assert.Empty(t, g.GetInEdges("pkgB/b.go::U.run"))
}

// AMBIGUOUS: an ungated function-value candidate that binds only to a unique
// same-named function in another module (confidence 0.45) lands no reference;
// the candidate placeholder records the label.
func TestNameOnlyWithhold_AmbiguousFnValueCandidate(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "lib.go::process", Kind: graph.KindFunction, Name: "process", FilePath: "lib.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "main.go::run", Kind: graph.KindFunction, Name: "run", FilePath: "main.go", Language: "go"})
	candidate := ungatedFnValueCandidateEdge("main.go::run", "process", "main.go", 3)
	g.AddEdge(candidate)

	assert.Equal(t, 0, ResolveFnValueCallbacks(g))
	assert.Nil(t, boundCallbackEdge(g, "main.go::run", "lib.go::process"))
	assert.Equal(t, "AMBIGUOUS", candidate.Meta[metaNameOnlyWithheld])
}

// importedPackageGraph is a caller in pkgA whose file imports pkgB, which holds
// the only function named process; the candidate is the qualified value at
// line 7, with its qualifier's import path when the qualifier names an import.
func importedPackageGraph(importPath string) (*graph.Graph, *graph.Edge) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "pkgA/a.go", Kind: graph.KindFile, FilePath: "pkgA/a.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkgA/a.go::run", Kind: graph.KindFunction, Name: "run", FilePath: "pkgA/a.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkgB/b.go", Kind: graph.KindFile, FilePath: "pkgB/b.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkgB/b.go::process", Kind: graph.KindFunction, Name: "process", FilePath: "pkgB/b.go", Language: "go"})
	g.AddEdge(&graph.Edge{From: "pkgA/a.go", To: "pkgB/b.go", Kind: graph.EdgeImports, FilePath: "pkgA/a.go", Line: 3})
	candidate := ungatedFnValueCandidateEdge("pkgA/a.go::run", "process", "pkgA/a.go", 7)
	if importPath != "" {
		candidate.Meta["fn_value_import"] = importPath
	}
	g.AddEdge(candidate)
	return g, candidate
}

// `Register(pkgB.process)`, whose qualifier is the import alias of the
// target's package, lands even at the AMBIGUOUS tier: the qualifier names the
// package.
func TestNameOnlyWithhold_AmbiguousFnValueQualifiedByImportLands(t *testing.T) {
	g, candidate := importedPackageGraph("example.com/m/pkgB")

	assert.Equal(t, 1, ResolveFnValueCallbacks(g))
	require.NotNil(t, boundCallbackEdge(g, "pkgA/a.go::run", "pkgB/b.go::process"))
	assert.Nil(t, candidate.Meta[metaNameOnlyWithheld])
}

// `x.process`, a field or method value on a variable, in a file that imports
// a package with a same-named function stays withheld: the import alone is a
// coincidence of names.
func TestNameOnlyWithhold_AmbiguousFnValueUnqualifiedImportStaysWithheld(t *testing.T) {
	g, candidate := importedPackageGraph("")

	assert.Equal(t, 0, ResolveFnValueCallbacks(g))
	assert.Nil(t, boundCallbackEdge(g, "pkgA/a.go::run", "pkgB/b.go::process"))
	assert.Equal(t, "AMBIGUOUS", candidate.Meta[metaNameOnlyWithheld])
}

// Controls: an ast_inferred reference without a confidence label (an
// interface-dispatch method value) still binds and is promoted to a
// reference, and a text_matched call (calls are out of scope) still binds.
func TestNameOnlyWithhold_ControlsStillBind(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "pkg/main.go", Kind: graph.KindFile, FilePath: "pkg/main.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkg/main.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "pkg/main.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkg/notifier.go::Notifier", Kind: graph.KindInterface, Name: "Notifier", FilePath: "pkg/notifier.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "pkg/email.go::EmailNotifier.Notify", Kind: graph.KindMethod, Name: "Notify", FilePath: "pkg/email.go", Language: "go", Meta: map[string]any{"receiver": "EmailNotifier"}})
	g.AddNode(&graph.Node{ID: "pkg/sms.go::SMSNotifier.Notify", Kind: graph.KindMethod, Name: "Notify", FilePath: "pkg/sms.go", Language: "go", Meta: map[string]any{"receiver": "SMSNotifier"}})
	read := &graph.Edge{
		From: "pkg/main.go::Caller", To: "unresolved::*.Notify", Kind: graph.EdgeReads,
		FilePath: "pkg/main.go", Line: 10, Meta: map[string]any{"receiver_type": "Notifier"},
	}
	g.AddEdge(read)
	New(g).ResolveAll()
	require.NotEqual(t, "unresolved::*.Notify", read.To, "interface-dispatch method value binds")
	assert.Equal(t, graph.EdgeReferences, read.Kind)
	assert.Equal(t, graph.OriginASTInferred, read.Origin)
	assert.Empty(t, read.ConfidenceLabel)
	assert.Nil(t, read.Meta[metaNameOnlyWithheld])

	calls := nameOnlyGraph("helper", graph.KindFunction)
	call := &graph.Edge{From: "pkgA/a.go::Caller", To: "unresolved::helper", Kind: graph.EdgeCalls, FilePath: "pkgA/a.go", Line: 5}
	calls.AddEdge(call)
	New(calls).ResolveAll()
	assert.Equal(t, "pkgB/b.go::helper", call.To)
	assert.Equal(t, graph.OriginTextMatched, call.Origin)
}
