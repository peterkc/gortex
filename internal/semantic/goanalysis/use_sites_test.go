package goanalysis

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const (
	useSitesCaller = "pkg/b/b.go::Caller"
	useSitesHello  = "pkg/a/a.go::Hello"
)

// useSitesFixture writes a module whose pkg/b Caller calls a.Hello once per
// line on lines 6 through 6+calls-1, and returns the nodes the graph needs.
func useSitesFixture(t *testing.T, root string, calls int) []*graph.Node {
	t.Helper()
	writeGoMod(t, root, "example.com/sites")
	writeFile(t, root, "pkg/a/a.go", "package a\n\nfunc Hello() int { return 1 }\n")
	var body strings.Builder
	body.WriteString("package b\n\nimport \"example.com/sites/pkg/a\"\n\nfunc Caller() int {\n")
	for range calls {
		body.WriteString("\t_ = a.Hello()\n")
	}
	body.WriteString("\treturn 0\n}\n")
	writeFile(t, root, "pkg/b/b.go", body.String())
	return []*graph.Node{
		{ID: useSitesHello, Kind: graph.KindFunction, Name: "Hello", FilePath: "pkg/a/a.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: useSitesCaller, Kind: graph.KindFunction, Name: "Caller", FilePath: "pkg/b/b.go", StartLine: 5, EndLine: 6 + calls, Language: "go"},
	}
}

// heuristicCall is an inferred call edge of Caller to Hello at line (0: no
// line, as a line-less heuristic row).
func heuristicCall(line int) *graph.Edge {
	edge := &graph.Edge{
		From: useSitesCaller, To: useSitesHello, Kind: graph.EdgeCalls,
		Confidence: 0.7, ConfidenceLabel: "INFERRED", Origin: graph.OriginASTInferred,
		Meta: map[string]any{"heuristic": "yes"}, // kept only by a confirmation in place
	}
	if line > 0 {
		edge.FilePath, edge.Line = "pkg/b/b.go", line
	}
	return edge
}

// helloCalls returns Caller's call edges to Hello, by line.
func helloCalls(t *testing.T, g graph.Store) map[int]*graph.Edge {
	t.Helper()
	out := map[int]*graph.Edge{}
	for _, edge := range g.GetOutEdges(useSitesCaller) {
		if edge.To != useSitesHello || edge.Kind != graph.EdgeCalls {
			continue
		}
		_, dup := out[edge.Line]
		require.False(t, dup, "two call edges at line %d", edge.Line)
		out[edge.Line] = edge
	}
	return out
}

func sortedLines(edges map[int]*graph.Edge) []int {
	lines := make([]int, 0, len(edges))
	for line := range edges {
		lines = append(lines, line)
	}
	sort.Ints(lines)
	return lines
}

func requireConfirmed(t *testing.T, edge *graph.Edge, line int) {
	t.Helper()
	require.NotNil(t, edge, "no call edge at line %d", line)
	assert.Equal(t, 1.0, edge.Confidence, "line %d", line)
	assert.Equal(t, graph.OriginLSPResolved, edge.Origin, "line %d", line)
}

func useSitesStores() map[string]func(*testing.T) graph.Store {
	return map[string]func(*testing.T) graph.Store{
		"memory": func(*testing.T) graph.Store { return graph.New() },
		"sqlite": func(t *testing.T) graph.Store {
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			return store
		},
	}
}

// Given heuristic call edges at each of three use lines, when the provider
// applies, then each edge is confirmed in place and none is added.
func TestGoUseApplyConfirmsEveryHeuristicCallSite(t *testing.T) {
	root := resolvedTempDir(t)
	g := graph.New()
	g.AddBatch(useSitesFixture(t, root, 3), []*graph.Edge{heuristicCall(6), heuristicCall(7), heuristicCall(8)})
	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	calls := helloCalls(t, g)
	require.Equal(t, []int{6, 7, 8}, sortedLines(calls))
	for _, line := range []int{6, 7, 8} {
		requireConfirmed(t, calls[line], line)
		assert.Equal(t, "yes", calls[line].Meta["heuristic"], "line %d: confirmed in place, not replaced", line)
	}
}

// Given a heuristic edge at a later use's line, stored before a line-less
// heuristic edge of the same pair, when the first use has no edge of its own,
// then it confirms the line-less edge, not the later use's edge, and the use
// between them adds its own edge.
func TestGoUseApplyLeavesOtherUseSitesToTheirUses(t *testing.T) {
	root := resolvedTempDir(t)
	g := graph.New()
	g.AddBatch(useSitesFixture(t, root, 3), []*graph.Edge{heuristicCall(8), heuristicCall(0)})
	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	calls := helloCalls(t, g)
	require.Equal(t, []int{0, 7, 8}, sortedLines(calls))
	for _, line := range []int{0, 7, 8} {
		requireConfirmed(t, calls[line], line)
	}
}

// Given more uses of one pair in one package than one apply chunk holds and
// one line-less heuristic edge, when the provider applies, then the line-less
// edge is confirmed once and every other use line gets its own edge, on both
// graph backends.
func TestGoUseApplyKeepsEveryLineAcrossApplyChunks(t *testing.T) {
	const calls = 600 // more than the 512 uses of one apply chunk
	for name, open := range useSitesStores() {
		t.Run(name, func(t *testing.T) {
			root := resolvedTempDir(t)
			g := open(t)
			g.AddBatch(useSitesFixture(t, root, calls), []*graph.Edge{heuristicCall(0)})
			_, err := newTestProvider(t).Enrich(g, root)
			require.NoError(t, err)
			got := helloCalls(t, g)
			want := []int{0}
			for line := 7; line < 6+calls; line++ { // the first use, line 6, took the line-less edge
				want = append(want, line)
			}
			require.Equal(t, want, sortedLines(got), fmt.Sprintf("%d call edges", len(got)))
			requireConfirmed(t, got[0], 0)
		})
	}
}

// Given two calls of fmt.Println on lines 7 and 8 and one line-less resolver
// stub, when the first use claims the stub, then the second use does not take
// the claimed edge again: it adds its own edge at its line.
func TestGoUseApplyKeepsEveryExternalUseLine(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/stdlib")
	writeFile(t, root, "main.go", "package main\n\nimport \"fmt\"\n\nfunc Greet() {\n\tfmt.Println(\"a\")\n\tfmt.Println(\"b\")\n}\n")
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "main.go::Greet", Kind: graph.KindFunction, Name: "Greet", FilePath: "main.go", StartLine: 5, EndLine: 8, Language: "go"},
	}, []*graph.Edge{{
		From: "main.go::Greet", To: "stdlib::fmt::Println", Kind: graph.EdgeCalls,
		ConfidenceLabel: "INFERRED", Origin: graph.OriginTextMatched,
	}})
	_, err := newTestProvider(t).Enrich(g, root)
	require.NoError(t, err)
	var lines []int
	for _, edge := range g.GetOutEdges("main.go::Greet") {
		if edge.To == "ext::go:fmt::Println" && edge.Kind == graph.EdgeCalls {
			assert.Equal(t, 1.0, edge.Confidence, "line %d", edge.Line)
			lines = append(lines, edge.Line)
		}
	}
	sort.Ints(lines)
	require.Equal(t, []int{0, 7}, lines, "the claimed line-less stub and the second use's own edge")
}
