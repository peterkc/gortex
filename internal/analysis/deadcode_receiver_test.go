package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Given a Go method whose named receiver nothing reads, extracted as the
// indexer stores it, when dead code is found with every opt-in kind, then the
// receiver node is never reported.
func TestDeadCodeSkipsGoReceiverNodes(t *testing.T) {
	const receiver = "pkg/foo.go::Server.Handle#param:s"
	result, err := languages.NewGoExtractor().Extract("pkg/foo.go", []byte(`package foo

type Server struct{}

func (s *Server) Handle() {}
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	require.NotNil(t, g.GetNode(receiver))
	for _, entry := range FindDeadCode(g, nil, nil, FindDeadCodeOptions{IncludeVariables: true, IncludeFields: true, IncludeConstants: true}) {
		require.NotEqual(t, receiver, entry.ID)
	}
}
