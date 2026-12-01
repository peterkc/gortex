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

// Given a method whose only incoming edge is its own receiver's member_of,
// when dead code is found through the contract-core view, both on the
// filtered backend query and on a composed reader that hides it, then the
// method is reported.
func TestContractCoreDeadCodeIgnoresOwnBindings(t *testing.T) {
	store := openContractCoreCapStore(t)
	store.AddBatch([]*graph.Node{
		{ID: "a/f.go::T", Name: "T", Kind: graph.KindType, RepoPrefix: "a", FilePath: "a/f.go", StartLine: 1, Language: "go"},
		{ID: "a/f.go::T.handle", Name: "handle", Kind: graph.KindMethod, RepoPrefix: "a", FilePath: "a/f.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "a/f.go::T.handle#param:t", Name: "t", Kind: graph.KindParam, RepoPrefix: "a", FilePath: "a/f.go", StartLine: 3, Language: "go", Meta: map[string]any{"receiver": true}},
	}, []*graph.Edge{
		{From: "a/f.go::T.handle", To: "a/f.go::T", Kind: graph.EdgeMemberOf, FilePath: "a/f.go", Line: 3},
		{From: "a/f.go::T.handle#param:t", To: "a/f.go::T.handle", Kind: graph.EdgeMemberOf, FilePath: "a/f.go", Line: 3},
	})
	ctx := withContractCoreReadErrors(t.Context())
	for name, reader := range map[string]graph.Reader{
		"filtered": newContractCoreEdges(store, ctx, nil),
		"composed": newContractCoreEdges(legacyOutlineReader{store}, ctx, nil),
	} {
		var ids []string
		for _, entry := range analysis.FindDeadCode(reader, nil, nil, analysis.FindDeadCodeOptions{RepoPrefixes: []string{"a"}}) {
			ids = append(ids, entry.ID)
		}
		assert.Contains(t, ids, "a/f.go::T.handle", name)
	}
	require.NoError(t, contractCoreReadError(ctx))
}
