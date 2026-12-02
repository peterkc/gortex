package indexer

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Given a function with its own local and a function literal whose closure
// node has a parameter and a local, when the function-shape strip runs, then
// the closure and its parameter go, its local goes with them instead of
// staying as a node with no owner, and the function's own local stays.
func TestStripFunctionShapeDropsLiteralLocals(t *testing.T) {
	const closure = "a.go::F#closure@+2"
	result := &parser.ExtractionResult{
		Nodes: []*graph.Node{
			{ID: "a.go::F", Kind: graph.KindFunction, Name: "F"},
			{ID: "a.go::F#local:y@+5", Kind: graph.KindLocal, Name: "y"},
			{ID: closure, Kind: graph.KindClosure, Name: "closure@4"},
			{ID: closure + "#param:v", Kind: graph.KindParam, Name: "v"},
			{ID: closure + "#local:x@+2", Kind: graph.KindLocal, Name: "x"},
		},
		Edges: []*graph.Edge{
			{From: "a.go::F#local:y@+5", To: "a.go::F", Kind: graph.EdgeMemberOf},
			{From: closure, To: "a.go::F", Kind: graph.EdgeMemberOf},
			{From: closure + "#param:v", To: closure, Kind: graph.EdgeParamOf},
			{From: closure + "#local:x@+2", To: closure, Kind: graph.EdgeMemberOf},
		},
	}
	stripFunctionShape(result)
	var nodes, edges []string
	for _, n := range result.Nodes {
		nodes = append(nodes, n.ID)
	}
	for _, e := range result.Edges {
		edges = append(edges, e.From+" -> "+e.To)
	}
	assert.Equal(t, []string{"a.go::F", "a.go::F#local:y@+5"}, nodes)
	assert.Equal(t, []string{"a.go::F#local:y@+5 -> a.go::F"}, edges)
}

// Given an indexed function F with a function literal, when a.go is saved
// with the literal's parameter renamed, a local added, the parameter removed,
// and then a second literal inserted above it, each save re-indexed through
// IndexFile or IncrementalReindexPaths on the in-memory and SQLite stores,
// then after each save the literal bindings are exactly those of the current
// source, and no node or edge of an earlier binding remains.
func TestGoLiteralNodesFollowIncrementalSaves(t *testing.T) {
	const (
		first  = "a.go::F#closure@+2"
		second = "a.go::F#closure@+3#1"
	)
	source := func(lines ...string) string {
		return "package a\n\nfunc F() {\n\t" + strings.Join(lines, "\n\t") + "\n}\n"
	}
	saves := []struct {
		src  string
		want []string
	}{
		{source("_ = func(w int) {", "\tx := w", "\t_ = x", "}"), []string{first + "#local:x@+2", first + "#param:w"}},
		{source("_ = func(w int) {", "\tx := w", "\ty := x", "\t_ = y", "}"), []string{first + "#local:x@+2", first + "#local:y@+3", first + "#param:w"}},
		{source("_ = func() {", "\tx := 1", "\t_ = x", "}"), []string{first + "#local:x@+2"}},
		{source("_ = func(a int) {}", "_ = func() {", "\tx := 1", "\t_ = x", "}"), []string{first + "#param:a", second + "#local:x@+2"}},
	}
	backends := map[string]func(t *testing.T) (*Indexer, graph.Store){
		"memory": func(t *testing.T) (*Indexer, graph.Store) {
			g := graph.New()
			return newTestIndexer(g), g
		},
		"sqlite": func(t *testing.T) (*Indexer, graph.Store) {
			return newSQLiteIndexer(t)
		},
	}
	literalBinding := func(id string) bool {
		return strings.Contains(id, "#closure@") && (strings.Contains(id, "#param:") || strings.Contains(id, "#local:"))
	}
	for backend, open := range backends {
		for _, path := range []string{"IndexFile", "IncrementalReindexPaths"} {
			t.Run(backend+"/"+path, func(t *testing.T) {
				dir := t.TempDir()
				file := filepath.Join(dir, "a.go")
				writeFile(t, file, source("_ = func(v int) {", "\tx := v", "\t_ = x", "}"))
				idx, g := open(t)
				_, err := idx.Index(dir)
				require.NoError(t, err)
				require.NotNil(t, g.GetNode(first+"#param:v"))
				for i, save := range saves {
					bumpMtime(t, file, save.src)
					if path == "IndexFile" {
						require.NoError(t, idx.IndexFile(file))
					} else {
						_, err := idx.IncrementalReindexPaths(dir, []string{file})
						require.NoError(t, err)
					}
					var got []string
					for _, n := range g.GetFileNodes("a.go") {
						if literalBinding(n.ID) {
							got = append(got, n.ID)
						}
					}
					slices.Sort(got)
					assert.Equal(t, save.want, got, "save %d", i)
					var stale []string
					for _, e := range g.AllEdges() {
						for _, end := range []string{e.From, e.To} {
							if literalBinding(end) && !slices.Contains(save.want, end) {
								stale = append(stale, string(e.Kind)+" "+e.From+" -> "+e.To)
							}
						}
					}
					assert.Empty(t, stale, "save %d", i)
				}
			})
		}
	}
}

// Given an indexed function F(x) whose body holds a function literal with two
// parameters, and a caller G, then F's signature shape is the one it has
// without the literal's bindings, F's parameter position index holds only x,
// and G's argument flows into F's x: the literal's parameters belong to its
// closure, not to F.
func TestGoLiteralLeavesTheFunctionShape(t *testing.T) {
	g := indexGoSource(t, `package a

func F(x int) int {
	f := func(v int, w string) int { return v + len(w) }
	return f(x, "")
}

func G(n int) int { return F(n) }
`).(*graph.Graph)
	const (
		fn      = "a.go::F"
		closure = fn + "#closure@+2"
	)
	node := g.GetNode(fn)
	require.NotNil(t, node)
	require.NotNil(t, g.GetNode(closure+"#param:v"))
	assert.Equal(t, map[string]map[int]string{fn: {0: fn + "#param:x"}}, buildParamPositionIndex(g, map[string]struct{}{fn: {}}))
	with := symbolShapeFor(g, node)
	for _, name := range []string{"v", "w"} {
		g.RemoveEdgesExact(g.GetOutEdges(closure + "#param:" + name))
	}
	assert.Equal(t, symbolShapeFor(g, node), with)
	var argOf []string
	for _, e := range g.GetInEdges(fn + "#param:x") {
		if e.Kind == graph.EdgeArgOf {
			argOf = append(argOf, e.From)
		}
	}
	assert.Contains(t, argOf, "a.go::G#param:n", "G's argument reaches F's x")
}
