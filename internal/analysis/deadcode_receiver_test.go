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

// Given unexported Go code extracted as the indexer stores it: a method whose
// only incoming edge is its own receiver's member_of, a function whose only
// incoming edges come from its own local and closure, and a method of the
// same type that the function calls, when dead code is found through the
// candidate capability and through the fallback re-check, then the method and
// the function are reported, and neither the type (its methods are member_of
// it) nor a method that satisfies an interface is reported.
func TestDeadCodeIgnoresOwnBindings(t *testing.T) {
	result, err := languages.NewGoExtractor().Extract("pkg/foo.go", []byte(`package foo

type server struct{}

func (s *server) handle() {}

func (s *server) used() {}

type stepper interface{ advanceCursor() }

func (s *server) advanceCursor() {}

func run(s *server) {
	x := 1
	f := func() int { return x }
	_ = f
}
`))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(result.Nodes, result.Edges)
	for _, id := range []string{"pkg/foo.go::server.handle#param:s", "pkg/foo.go::run#local:x@+2", "pkg/foo.go::run#closure@+3"} {
		require.NotNil(t, g.GetNode(id), id)
	}
	g.AddEdge(&graph.Edge{From: "pkg/foo.go::run", To: "pkg/foo.go::server.used", Kind: graph.EdgeCalls, FilePath: "pkg/foo.go", Line: 10})
	// Interface satisfaction comes from the resolver, not the extractor.
	g.AddEdge(&graph.Edge{From: "pkg/foo.go::server", To: "pkg/foo.go::stepper", Kind: graph.EdgeImplements, FilePath: "pkg/foo.go", Line: 3})
	for name, reader := range map[string]graph.Reader{"candidator": g, "fallback": legacyDeadCodeReader{g}} {
		reported := map[string]bool{}
		for _, entry := range FindDeadCode(reader, nil, nil) {
			reported[entry.ID] = true
		}
		require.True(t, reported["pkg/foo.go::server.handle"], "%s: a method used only by its receiver is dead", name)
		require.True(t, reported["pkg/foo.go::run"], "%s: a function used only by its local and closure is dead", name)
		require.False(t, reported["pkg/foo.go::server.used"], "%s: a called method is used", name)
		require.False(t, reported["pkg/foo.go::server"], "%s: a type with methods is used", name)
		require.False(t, reported["pkg/foo.go::server.advanceCursor"], "%s: a method that satisfies an interface is used", name)
	}
}
