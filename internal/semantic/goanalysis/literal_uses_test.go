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
