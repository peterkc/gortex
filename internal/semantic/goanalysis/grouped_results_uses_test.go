package goanalysis

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// filesUseGraph extracts each file (repo-relative path to source) with the
// Go extractor into one graph, applies the provider, and returns the graph.
func filesUseGraph(t *testing.T, files map[string]string) *graph.Graph {
	t.Helper()
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/lit")
	g := graph.New()
	for path, src := range files {
		writeFile(t, root, path, src)
		result, err := languages.NewGoExtractor().Extract(path, []byte(src))
		require.NoError(t, err)
		g.AddBatch(result.Nodes, result.Edges)
	}
	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	return g
}

// sortedReferenceLines returns referenceLines sorted.
func sortedReferenceLines(g *graph.Graph, from, to string) []int {
	lines := referenceLines(g, from, to)
	sort.Ints(lines)
	return lines
}

// Given constants in an iota block (enum-member nodes), in a grouped block
// without iota and alone, when the extractor and the provider run, then each
// read is a references edge to the constant's own node at the use line,
// whatever its node kind.
func TestGoConstUsesLinkToEnumMembersAndConstants(t *testing.T) {
	const use = "pkg/a/a.go::Use"
	g := literalUseGraph(t, `package a

type Color int

const (
	Red Color = iota
	Green
)

const (
	Small = 1
	Large = 2
)

const Single = 3

func Use() int {
	c := Red
	_ = Green
	return int(c) + Small + Single
}
`)
	require.Equal(t, graph.KindEnumMember, g.GetNode("pkg/a/a.go::Red").Kind)
	require.Equal(t, graph.KindConstant, g.GetNode("pkg/a/a.go::Small").Kind)
	for name, lines := range map[string][]int{"Red": {18}, "Green": {19}, "Small": {20}, "Single": {20}} {
		assert.Equal(t, lines, sortedReferenceLines(g, use, "pkg/a/a.go::"+name), name)
	}
}

// Given an iota const A at package level in a.go and a function-level iota
// const A in b.go, when the extractor and the provider run, then each read
// of A links to the node of its own file, never to the other file's A.
func TestGoConstUsesStayInTheirFile(t *testing.T) {
	g := filesUseGraph(t, map[string]string{
		"pkg/a/a.go": "package a\n\nconst (\n\tA = iota\n\tB\n)\n\nfunc UseA() int { return A + B }\n",
		"pkg/a/b.go": "package a\n\nfunc UseLocal() int {\n\tconst (\n\t\tA = iota + 5\n\t)\n\treturn A\n}\n",
	})
	assert.Equal(t, []int{8}, sortedReferenceLines(g, "pkg/a/a.go::UseA", "pkg/a/a.go::A"))
	assert.Empty(t, referenceLines(g, "pkg/a/a.go::UseA", "pkg/a/b.go::A"))
	assert.Equal(t, []int{7}, sortedReferenceLines(g, "pkg/a/b.go::UseLocal", "pkg/a/b.go::A"))
	assert.Empty(t, referenceLines(g, "pkg/a/b.go::UseLocal", "pkg/a/a.go::A"))
}

// Given a package-level var ( ... ) block with a single-name and a two-name
// spec, when the extractor and the provider run, then each read is a
// references edge to the var's node at the use line.
func TestGoGroupedVarUsesLinkToTheirNodes(t *testing.T) {
	const use = "pkg/a/a.go::Use"
	g := literalUseGraph(t, `package a

var (
	Limit = 3
	name, label string
)

func Use() string {
	if Limit > 0 {
		return name
	}
	return label
}
`)
	for name, lines := range map[string][]int{"Limit": {9}, "name": {10}, "label": {12}} {
		assert.Equal(t, lines, sortedReferenceLines(g, use, "pkg/a/a.go::"+name), name)
	}
}

// Given a function with named results n and err, a top-level literal with
// named result lr, and a literal nested in it whose own result is also
// named lr two lines below, when the extractor and the provider run, then
// reads of n, err and the literal's lr link to their result nodes, and the
// nested literal's lr (line 7) links to no lr.
func TestGoNamedResultUsesLinkToTheResultNodes(t *testing.T) {
	const (
		fn = "pkg/a/a.go::F"
		lr = fn + "#closure@+3#param:lr"
	)
	g := literalUseGraph(t, `package a

func F(x int) (n int, err error) {
	n = x
	f := func() (lr int) {
		lr = n
		g := func() (lr int) { lr = 2; return lr }
		_ = g
		return lr
	}
	_ = f
	return n, err
}
`)
	require.NotNil(t, g.GetNode(fn+"#param:n"))
	require.NotNil(t, g.GetNode(lr))
	n := referenceLines(g, fn, fn+"#param:n")
	for _, line := range []int{6, 12} {
		assert.Contains(t, n, line, "n")
	}
	assert.Contains(t, referenceLines(g, fn, fn+"#param:err"), 12)
	lrLines := referenceLines(g, fn, lr)
	assert.Contains(t, lrLines, 9)
	assert.NotContains(t, lrLines, 7, "the nested literal's lr is another variable")
}

// Given a function whose named result out is set and read at the top level
// and shadowed by a local out in an inner block, when the extractor and the
// provider run, then the outer uses link to the result node and the inner
// read to the local, never the other way round, even when the local is
// declared on the result's own line.
func TestGoNamedResultReadBesideAShadowingLocalLinksToTheResult(t *testing.T) {
	const fn = "pkg/a/a.go::F"
	g := literalUseGraph(t, `package a

func F(x int) (out int) {
	out = x
	if x > 0 {
		out := 2
		return out
	}
	return out
}

func G() (v int) { if true { v := 1; _ = v }; return v }
`)
	result, local := fn+"#param:out", fn+"#local:out@+4"
	require.NotNil(t, g.GetNode(result))
	require.NotNil(t, g.GetNode(local))
	assert.Equal(t, []int{4, 9}, sortedReferenceLines(g, fn, result))
	assert.Equal(t, []int{7}, sortedReferenceLines(g, fn, local))
	const gn = "pkg/a/a.go::G"
	result, local = gn+"#param:v", gn+"#local:v@+1"
	require.NotNil(t, g.GetNode(result))
	require.NotNil(t, g.GetNode(local))
	assert.Equal(t, []int{12}, sortedReferenceLines(g, gn, result), "a result and a local on one line")
	assert.Equal(t, []int{12}, sortedReferenceLines(g, gn, local))
}

// Given a literal whose nested literal on the same line names its result
// like the outer literal's, when the extractor and the provider run, then
// the nested result's read links to no node: a nested literal's result maps
// to nothing, even beside a same-line outer result.
func TestGoSameLineNestedLiteralResultStaysUnmapped(t *testing.T) {
	const fn = "pkg/a/a.go::F"
	g := literalUseGraph(t, `package a

func F() int {
	f := func() (r int) { g := func() (r int) { r = 1; return r }; _ = g; return 0 }
	return f()
}
`)
	outer := fn + "#closure@+2#param:r"
	require.NotNil(t, g.GetNode(outer))
	assert.Empty(t, referenceLines(g, fn, outer))
}

// Given a method of a generic type with a named result, when the provider
// applies, then the result's reads are NOT linked. This records the known
// limit receivers and params share, not the wanted result: the node's owner
// keeps the type arguments (Box[T].Get), the expected owner from the AST
// drops them (Box.Get), and the owner check refuses the match.
func TestGoNamedResultOfAGenericTypeStaysUnlinked(t *testing.T) {
	const result = "pkg/a/a.go::Box[T].Get#param:v"
	g := literalUseGraph(t, `package a

type Box[T any] struct{ w T }

func (b *Box[T]) Get() (v T) {
	v = b.w
	return v
}
`)
	require.NotNil(t, g.GetNode(result))
	for _, e := range g.GetInEdges(result) {
		assert.NotEqual(t, graph.EdgeReferences, e.Kind, "generic result read linked: %+v", e)
	}
}

// Given a function whose local `var g = func() {...}` holds a nested literal
// that names a param and a result like the function's own, when the extractor
// and the provider run, then the nested literal's reads link to nothing and
// only the function's own reads link to its param and result: a literal in a
// var declaration is a literal like any other.
func TestGoNestedLiteralInALocalVarDeclStaysUnmapped(t *testing.T) {
	const fn = "pkg/a/a.go::F"
	g := literalUseGraph(t, `package a

func F(x int) (err error) {
	var g = func() { h := func(x int) (err error) { _ = x; return err }; _ = h }
	_ = g
	_ = x
	return err
}
`)
	require.NotNil(t, g.GetNode(fn+"#param:x"))
	require.NotNil(t, g.GetNode(fn+"#param:err"))
	assert.Equal(t, []int{6}, sortedReferenceLines(g, fn, fn+"#param:x"))
	assert.Equal(t, []int{7}, sortedReferenceLines(g, fn, fn+"#param:err"))
}
