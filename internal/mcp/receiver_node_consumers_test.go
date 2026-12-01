package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

// Given a Go method with a named receiver and one declared parameter,
// extracted as the indexer stores it, then the change-contract parameter
// count is 1, the file summary lists no receiver node, and explore never
// offers it as a place to edit: the receiver is no declared parameter and no
// definition.
func TestGoReceiverNodeLeavesParamCountAndFileSummary(t *testing.T) {
	const method = "pkg/foo.go::Server.Handle"
	result, err := languages.NewGoExtractor().Extract("pkg/foo.go", []byte(`package foo

type Server struct{}

func (s *Server) Handle(x int) int { return x }
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	require.NotNil(t, g.GetNode(method+"#param:s"))

	s := newTestServer(t)
	s.graph = g
	assert.Equal(t, 1, s.paramCount(context.Background(), method))

	summary := stripNonDefinitionNodes(&query.SubGraph{Nodes: g.GetFileNodes("pkg/foo.go")})
	for _, n := range summary.Nodes {
		assert.NotEqual(t, method+"#param:s", n.ID)
	}
	assert.NotEmpty(t, summary.Nodes)
	assert.False(t, exploreLocalizableKind(g.GetNode(method+"#param:s").Kind))
}
