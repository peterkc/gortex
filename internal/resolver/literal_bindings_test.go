package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// literalScopeGraph is a Go function Handler(t) with a local err on line 2,
// and a function literal on line 3 whose own parameter t and local err (line
// 4) are nodes under its closure. reads holds Handler's reads of t and err on
// line 10, after the literal: reads inside a literal are attributed to the
// enclosing function too, so only the line tells them apart.
func literalScopeGraph() (g *graph.Graph, reads map[string]*graph.Edge) {
	const (
		file    = "pkg/foo.go"
		owner   = file + "::Handler"
		closure = owner + "#closure@+3"
	)
	g = graph.New()
	for _, n := range []*graph.Node{
		{ID: owner, Kind: graph.KindFunction, Name: "Handler", StartLine: 1, EndLine: 11},
		{ID: owner + "#param:t", Kind: graph.KindParam, Name: "t", StartLine: 1, EndLine: 1},
		{ID: owner + "#local:err@+2", Kind: graph.KindLocal, Name: "err", StartLine: 2, EndLine: 2},
		{ID: closure, Kind: graph.KindClosure, Name: "closure@3", StartLine: 3, EndLine: 6},
		{ID: closure + "#param:t", Kind: graph.KindParam, Name: "t", StartLine: 3, EndLine: 3},
		{ID: closure + "#local:err@+2", Kind: graph.KindLocal, Name: "err", StartLine: 4, EndLine: 4},
	} {
		n.FilePath, n.Language = file, "go"
		g.AddNode(n)
	}
	reads = map[string]*graph.Edge{}
	for _, name := range []string{"t", "err"} {
		reads[name] = &graph.Edge{From: owner, To: "unresolved::" + name, Kind: graph.EdgeReads, FilePath: file, Line: 10}
		g.AddEdge(reads[name])
	}
	return g, reads
}

// Given a function's parameter t and local err, and a function literal with
// its own parameter t and a later local err, when the bare-name binder runs
// over the whole graph or over the file, then the function's reads after the
// literal still bind to the function's own t and err, as they do with no
// literal nodes: the literal's bindings are not in the function's scope.
func TestBindBareNameScopeRefs_LiteralBindingsStayOutOfScope(t *testing.T) {
	for name, bind := range map[string]func(*Resolver){
		"graph": func(r *Resolver) { r.bindBareNameScopeRefs() },
		"file":  func(r *Resolver) { r.bindBareNameScopeRefsForFile("pkg/foo.go") },
	} {
		t.Run(name, func(t *testing.T) {
			g, reads := literalScopeGraph()
			bind(New(g))
			assert.Equal(t, "pkg/foo.go::Handler#param:t", reads["t"].To)
			assert.Equal(t, "pkg/foo.go::Handler#local:err@+2", reads["err"].To)
		})
	}
}

// Given a same-file constant TIMEOUT_MS read by DoWork on line 12, outside a
// function literal on line 3 whose parameter is also named TIMEOUT_MS, when
// value refs resolve, then the read binds to the constant: a literal's
// binding does not shadow the function's reads.
func TestValueRefLiteralBindingDoesNotShadowTheFunction(t *testing.T) {
	g := graph.New()
	for _, n := range []*graph.Node{
		{ID: "f.go::TIMEOUT_MS", Kind: graph.KindConstant, Name: "TIMEOUT_MS", StartLine: 1},
		{ID: "f.go::DoWork", Kind: graph.KindFunction, Name: "DoWork", StartLine: 2, EndLine: 13},
		{ID: "f.go::DoWork#closure@+2", Kind: graph.KindClosure, Name: "closure@3", StartLine: 3, EndLine: 5},
		{ID: "f.go::DoWork#closure@+2#param:TIMEOUT_MS", Kind: graph.KindParam, Name: "TIMEOUT_MS", StartLine: 3},
	} {
		n.FilePath, n.Language = "f.go", "go"
		g.AddNode(n)
	}
	valueRefCandidate(g, "f.go::DoWork", "TIMEOUT_MS", "f.go", 12)
	assert.Equal(t, 1, ResolveValueRefs(g))
	require.NotNil(t, readsEdge(g, "f.go::DoWork", "f.go::TIMEOUT_MS"))
}
