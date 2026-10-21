package graph

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReindexEdgeConvergenceSingleSlot(t *testing.T) {
	g := New()
	g.AddNode(&Node{ID: "a::A", Name: "A", Kind: KindFunction, FilePath: "a", RepoPrefix: "repo"})
	g.AddNode(&Node{ID: "b::B", Name: "B", Kind: KindFunction, FilePath: "b", RepoPrefix: "repo"})

	first := &Edge{From: "a::A", To: "unresolved::first", Kind: EdgeCalls, FilePath: "a", Line: 3}
	second := &Edge{From: "a::A", To: "unresolved::second", Kind: EdgeCalls, FilePath: "a", Line: 3}
	g.AddEdge(first)
	g.AddEdge(second)
	require.Len(t, g.AllEdges(), 2) // Populate the snapshot before the slot count changes.

	for _, e := range []*Edge{first, second} {
		oldTo := e.To
		e.To = "b::B"
		g.ReindexEdge(e, oldTo)
	}

	out := g.GetOutEdges("a::A")
	in := g.GetInEdges("b::B")
	assert.Len(t, out, 1, "converging identities must share one outgoing slot")
	assert.Len(t, in, 1, "converging identities must share one incoming slot")
	assert.Equal(t, 1, g.EdgeCount(), "only one unique edge remains")
	assert.Equal(t, 1, g.RepoMemoryEstimate("repo").EdgeCount)
	assert.Empty(t, g.GetInEdges("unresolved::first"))
	assert.Empty(t, g.GetInEdges("unresolved::second"))
	assert.Len(t, g.AllEdges(), 1, "the cached snapshot must lose the duplicate slot")

	// Re-adding and removing the surviving identity must use consistent sidecars.
	g.AddEdge(second)
	assert.Len(t, g.GetOutEdges("a::A"), 1)
	assert.Len(t, g.GetInEdges("b::B"), 1)
	assert.Equal(t, 1, g.EdgeCount())
	require.True(t, g.RemoveEdge("a::A", "b::B", EdgeCalls))
	assert.Empty(t, g.GetOutEdges("a::A"))
	assert.Empty(t, g.GetInEdges("b::B"))
	assert.Zero(t, g.EdgeCount())
	assert.Zero(t, g.RepoMemoryEstimate("repo").EdgeCount)
	assert.Empty(t, g.AllEdges())
}
