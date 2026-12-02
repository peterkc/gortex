package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

// Given an unused Go function with one declared parameter whose body holds a
// function literal with a parameter and a local, extracted as the indexer
// stores it, then the function's change-contract parameter count is 1, the
// file summary lists none of the literal's bindings, explore never offers
// them as a place to edit, and dead code still reports the function: the
// literal's bindings hang off its closure, not off the function.
func TestGoLiteralNodesLeaveTheFunctionConsumers(t *testing.T) {
	const fn = "pkg/foo.go::run"
	result, err := languages.NewGoExtractor().Extract("pkg/foo.go", []byte(`package foo

func run(x int) int {
	f := func(v int) int {
		y := v
		return y
	}
	return f(x)
}
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	var bindings []string
	for _, n := range g.GetFileNodes("pkg/foo.go") {
		if strings.Contains(n.ID, "#closure@") && n.Kind != graph.KindClosure {
			bindings = append(bindings, n.ID)
		}
	}
	require.ElementsMatch(t, []string{fn + "#closure@+2#param:v", fn + "#closure@+2#local:y@+2"}, bindings)

	s := newTestServer(t)
	s.graph = g
	assert.Equal(t, 1, s.paramCount(context.Background(), fn))

	summary := stripNonDefinitionNodes(&query.SubGraph{Nodes: g.GetFileNodes("pkg/foo.go")})
	require.NotEmpty(t, summary.Nodes)
	for _, n := range summary.Nodes {
		assert.NotContains(t, bindings, n.ID)
	}
	for _, id := range bindings {
		assert.False(t, exploreLocalizableKind(g.GetNode(id).Kind), id)
	}

	var dead []string
	for _, entry := range analysis.FindDeadCode(g, nil, nil) {
		dead = append(dead, entry.ID)
	}
	assert.Contains(t, dead, fn)
}
