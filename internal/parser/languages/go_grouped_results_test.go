package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const groupedResultsSource = `package foo

var (
	a = 1
	b, c int
)

var d int

type H func() (r int)

type I interface {
	M() (q int)
}

func F(x int) (n int, err error) {
	var (
		gx int
	)
	_ = gx
	y := n
	_ = y
	_ = func() (lr int) {
		_ = func() (nr int) { return }
		return
	}
	return
}

func G() (int, error) { return 0, nil }

func B() (_ int) { return }

func Asm() (s int)
`

// definesLine returns the line of the one defines edge into id, or fails.
func definesLine(t *testing.T, fix *extractedFixture, id string) int {
	t.Helper()
	var lines []int
	for _, e := range fix.edgesByKind[graph.EdgeDefines] {
		if e.To == id {
			lines = append(lines, e.Line)
		}
	}
	require.Len(t, lines, 1, "defines edges into %s", id)
	return lines[0]
}

// Given a package-level var ( ... ) block with one single-name and one
// two-name spec, an ungrouped package var, and a function with its own
// var ( ... ) block, when the Go extractor runs, then each grouped package
// var is a KindVariable node <file>::<name> on its spec's line, defined by
// the file on that line; the ungrouped var keeps its node; and the
// function's grouped var gets no file-scope node, only its local.
func TestGoGroupedPackageVarsAreVariableNodes(t *testing.T) {
	fix := runGoExtract(t, groupedResultsSource)
	for name, line := range map[string]int{"a": 4, "b": 5, "c": 5, "d": 8} {
		id := "pkg/foo.go::" + name
		n := fix.nodesByID[id]
		require.NotNil(t, n, id)
		assert.Equal(t, graph.KindVariable, n.Kind, id)
		assert.Equal(t, line, n.StartLine, id)
		assert.Equal(t, line, n.EndLine, id)
		assert.Equal(t, line, definesLine(t, fix, id), id)
	}
	assert.Nil(t, fix.nodesByID["pkg/foo.go::gx"], "a function's var block is no package var")
	assert.NotNil(t, fix.nodesByID["pkg/foo.go::F#local:gx@+3"])
}

// Given a function with a declared parameter and two named results, a
// bodyless function with a named result, functions with unnamed and blank
// results, a function type and an interface method with named results, and
// a top-level literal and a nested literal with named results, when the Go
// extractor runs, then each named result of a declaration or top-level
// literal is a KindParam node marked result=true with its type and no
// position, linked to its owner by member_of only, and the others get no
// node. The declared parameter keeps position 0 and its param_of edge.
func TestGoNamedResultsAreResultNodes(t *testing.T) {
	fix := runGoExtract(t, groupedResultsSource)
	const fn = "pkg/foo.go::F"
	const literal = fn + "#closure@+8"
	want := map[string]struct {
		owner, typ string
		line       int
	}{
		fn + "#param:n":           {fn, "int", 16},
		fn + "#param:err":         {fn, "error", 16},
		literal + "#param:lr":     {literal, "int", 23},
		"pkg/foo.go::Asm#param:s": {"pkg/foo.go::Asm", "int", 34},
	}
	var results []string
	for _, n := range fix.nodesByKind[graph.KindParam] {
		if n.Meta["result"] == true {
			results = append(results, n.ID)
		}
	}
	assert.ElementsMatch(t, []string{fn + "#param:n", fn + "#param:err", literal + "#param:lr", "pkg/foo.go::Asm#param:s"}, results)
	for id, w := range want {
		n := fix.nodesByID[id]
		require.NotNil(t, n, id)
		assert.Equal(t, w.line, n.StartLine, id)
		assert.Equal(t, map[string]any{"result": true, "type": w.typ}, n.Meta, id)
		assert.Equal(t, w.owner, receiverEdge(t, fix, id, graph.EdgeMemberOf).To, id)
		for _, e := range fix.edgesByOwner[id] {
			assert.NotEqual(t, graph.EdgeParamOf, e.Kind, "a result is no declared parameter: %s", id)
			assert.NotEqual(t, graph.EdgeTypedAs, e.Kind, "a result's type stays in Meta: %s", id)
		}
	}
	for _, name := range []string{"r", "q", "nr", "_"} {
		for _, n := range fix.nodesByKind[graph.KindParam] {
			assert.NotEqual(t, name, n.Name, "no node for result %s: %s", name, n.ID)
		}
	}
	x := fix.nodesByID[fn+"#param:x"]
	require.NotNil(t, x)
	assert.Equal(t, 0, x.Meta["position"])
	assert.Equal(t, fn, receiverEdge(t, fix, x.ID, graph.EdgeParamOf).To)
}

// Given a function whose body reads its named result n into a local, when
// the Go extractor runs, then the dataflow edge starts at the result node,
// and no dataflow edge names unresolved::n.
func TestGoNamedResultReadsBindToTheResultNode(t *testing.T) {
	fix := runGoExtract(t, groupedResultsSource)
	const result = "pkg/foo.go::F#param:n"
	fromResult := false
	for _, e := range fix.edgesByKind[graph.EdgeValueFlow] {
		assert.NotEqual(t, "unresolved::n", e.From, "%+v", e)
		if e.From == result && e.To == "pkg/foo.go::F#local:y@+6" {
			fromResult = true
		}
	}
	assert.True(t, fromResult, "value_flow n -> y starts at the result node")
}
