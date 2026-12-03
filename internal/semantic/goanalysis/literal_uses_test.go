package goanalysis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// literalUseGraph extracts src as pkg/a/a.go with the Go extractor, applies
// the provider, and returns the graph.
func literalUseGraph(t *testing.T, src string) *graph.Graph {
	t.Helper()
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/lit")
	writeFile(t, root, "pkg/a/a.go", src)
	result, err := languages.NewGoExtractor().Extract("pkg/a/a.go", []byte(src))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	_, err = newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	return g
}

// referenceLines returns the lines of the references edges from from to to.
func referenceLines(g *graph.Graph, from, to string) []int {
	var out []int
	for _, e := range g.GetOutEdges(from) {
		if e.To == to && e.Kind == graph.EdgeReferences {
			out = append(out, e.Line)
		}
	}
	return out
}

// Given a function whose parameter t has the same name as the parameter of a
// function literal one line below, and a local x in the literal, when the
// extractor and the provider run, then each read inside the literal is a
// references edge from the function to the literal's own node at the use
// line, and the function's read of its own t goes to its own parameter.
func TestGoLiteralUsesLinkToTheLiteralNodes(t *testing.T) {
	const (
		run      = "pkg/a/a.go::Run"
		literal  = run + "#closure@+2"
		literalT = literal + "#param:t"
		literalX = literal + "#local:x@+2"
	)
	g := literalUseGraph(t, `package a

func Run(t int) int {
	f := func(t int) int {
		x := t
		return x
	}
	return f(t)
}
`)
	require.NotNil(t, g.GetNode(literalT))
	require.NotNil(t, g.GetNode(literalX))
	assert.Equal(t, []int{5}, referenceLines(g, run, literalT))
	assert.Equal(t, []int{6}, referenceLines(g, run, literalX))
	assert.Equal(t, []int{8}, referenceLines(g, run, run+"#param:t"))
}

// Given a function literal nested in another, where the function and both
// literals name their parameter t on consecutive lines, when the extractor
// and the provider run, then the nested literal's t has no node and its read
// links to no t at all: a literal's binding maps only to a node on its own
// line, never to the outer literal's or the function's t nearby. The outer
// literal's and the function's reads still link to their own nodes.
func TestGoNestedLiteralUsesStayUnmapped(t *testing.T) {
	const (
		run      = "pkg/a/a.go::Run"
		literalT = run + "#closure@+2#param:t"
	)
	g := literalUseGraph(t, `package a

func Run(t int) int {
	f := func(t int) int {
		g := func(t int) int {
			return t
		}
		return g(t)
	}
	return f(t)
}
`)
	for _, target := range []string{run + "#param:t", literalT} {
		assert.NotContains(t, referenceLines(g, run, target), 6, target)
	}
	assert.Equal(t, []int{8}, referenceLines(g, run, literalT))
	assert.Equal(t, []int{10}, referenceLines(g, run, run+"#param:t"))
}

// Given a function literal and a literal nested in it on the same line, both
// naming their parameter t, when the extractor and the provider run, then the
// nested literal's read of t links to no t: it has no node, and the outer
// literal's t on the same line is another variable.
func TestGoSameLineNestedLiteralUsesStayUnmapped(t *testing.T) {
	const run = "pkg/a/a.go::Run"
	g := literalUseGraph(t, `package a

func check(int) {}

func Run(run func(string, func(int))) {
	run("a", func(t int) { run("b", func(t int) { check(t) }) })
}
`)
	outer := run + "#closure@+2#param:t"
	require.NotNil(t, g.GetNode(outer))
	assert.Empty(t, referenceLines(g, run, outer))
}

// Given a function local v and, two lines below, a select receive variable v
// inside a function literal (a local with no node, since the extractor emits
// none for select receives), when the extractor and the provider run, then
// the literal's read of its v links to no v, and the function's own read of
// v links to the function's local: a literal local maps only to a node on its
// own line.
func TestGoLiteralLocalWithoutANodeStaysUnmapped(t *testing.T) {
	const (
		run   = "pkg/a/a.go::Run"
		local = run + "#local:v@+2"
	)
	g := literalUseGraph(t, `package a

func Run(ch chan int) int {
	v := 1
	f := func() int {
		select { case v := <-ch:
			return v
		}
		return 0
	}
	return f() + v
}
`)
	require.NotNil(t, g.GetNode(local))
	assert.Equal(t, []int{11}, referenceLines(g, run, local))
}
