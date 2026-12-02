package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

// Given an unused Go function with one declared parameter and two named
// results, extracted as the indexer stores it, then its change-contract
// parameter count is 1, the file summary lists no result node, explore never
// offers one as a place to edit, and dead code still reports the function.
func TestGoNamedResultsLeaveTheFunctionConsumers(t *testing.T) {
	const fn = "pkg/foo.go::run"
	result, err := languages.NewGoExtractor().Extract("pkg/foo.go", []byte(`package foo

func run(x int) (n int, err error) {
	n = x
	return
}
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	results := []string{fn + "#param:n", fn + "#param:err"}
	for _, id := range results {
		require.NotNil(t, g.GetNode(id), id)
	}

	s := newTestServer(t)
	s.graph = g
	assert.Equal(t, 1, s.paramCount(context.Background(), fn))

	summary := stripNonDefinitionNodes(&query.SubGraph{Nodes: g.GetFileNodes("pkg/foo.go")})
	require.NotEmpty(t, summary.Nodes)
	for _, n := range summary.Nodes {
		assert.NotContains(t, results, n.ID)
	}
	for _, id := range results {
		assert.False(t, exploreLocalizableKind(g.GetNode(id).Kind), id)
	}

	var dead []string
	for _, entry := range analysis.FindDeadCode(g, nil, nil) {
		dead = append(dead, entry.ID)
	}
	assert.Contains(t, dead, fn)
}
