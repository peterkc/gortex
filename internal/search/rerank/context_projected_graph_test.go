package rerank

import (
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestProjectionInheritsGraphNodeIdentityWithEdges(t *testing.T) {
	src := &Context{GraphNodeID: func(id string) string { return strings.TrimPrefix(id, "repo/") }}
	src.SeedEdgeCaches(map[string][]*graph.Edge{"a": nil}, map[string][]*graph.Edge{"a": nil}, true)
	var dst Context
	dst.InheritEdgeCacheFrom(src)
	if got := dst.EdgeCacheHitRate([]string{"repo/a"}); got != 1 {
		t.Fatalf("inherited edge-hit rate for a projected ID = %v, want 1", got)
	}
}

func TestProjectionInheritsGraphFileIdentity(t *testing.T) {
	src := &Context{GraphFilePath: func(path string) string { return strings.TrimPrefix(path, "repo/") }}
	var dst Context
	dst.InheritEdgeCacheFrom(src)
	if dst.GraphFilePath == nil || dst.GraphFilePath("repo/api.go") != "api.go" {
		t.Fatal("inherited graph context must read files in storage coordinates")
	}
}

func TestProjectionCountsStoredEdgeCacheHits(t *testing.T) {
	c := &Context{GraphNodeID: func(id string) string { return strings.TrimPrefix(id, "repo/") }}
	c.SeedEdgeCaches(map[string][]*graph.Edge{"a": nil}, map[string][]*graph.Edge{"a": nil}, true)
	if got := c.EdgeCacheHitRate([]string{"repo/a", "repo/b"}); got != 0.5 {
		t.Fatalf("cache hit rate = %v, want 0.5", got)
	}
}

func TestProjectionFetchesAndCountsStoredEdges(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a", Kind: graph.KindFunction})
	g.AddNode(&graph.Node{ID: "b", Kind: graph.KindFunction})
	g.AddEdge(&graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls})
	c := &Context{Graph: g, GraphNodeID: func(id string) string { return strings.TrimPrefix(id, "repo/") }}
	c.Prepare([]*Candidate{{Node: &graph.Node{ID: "repo/a"}}, {Node: &graph.Node{ID: "repo/b"}}})
	if in, out := c.fanInMax, c.fanOutMax; in != 1 || out != 1 {
		t.Fatalf("stored edges must inform fan degrees: in=%d out=%d", in, out)
	}
}

func TestProjectionReadsStoredIncomingAndOutgoingEdges(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a", Kind: graph.KindFunction})
	g.AddNode(&graph.Node{ID: "b", Kind: graph.KindFunction})
	g.AddEdge(&graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls})
	c := &Context{Graph: g, GraphNodeID: func(id string) string { return strings.TrimPrefix(id, "repo/") }}
	out := c.outEdges("repo/a")
	if len(out) != 1 || out[0].To != "b" {
		t.Fatalf("outgoing edge lookup used the wrong graph key: %v", out)
	}
	in := c.inEdges("repo/b")
	if len(in) != 1 || in[0].From != "a" {
		t.Fatalf("incoming edge lookup used the wrong graph key: %v", in)
	}
}

func TestProjectionTranslatesEveryGraphIDWithoutChangingInput(t *testing.T) {
	ids := []string{"repo/a", "repo/b"}
	c := &Context{GraphNodeID: func(id string) string { return strings.TrimPrefix(id, "repo/") }}
	if got := c.graphNodeIDs(ids); !slices.Equal(got, []string{"a", "b"}) || !slices.Equal(ids, []string{"repo/a", "repo/b"}) {
		t.Fatalf("translated IDs=%v, original IDs=%v", got, ids)
	}
}
