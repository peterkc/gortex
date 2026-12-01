package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

const (
	receiverNodeMethod = "a.go::S.M"
	receiverNodeID     = receiverNodeMethod + "#param:s"
)

// receiverNodeIndex indexes one Go file whose method M passes its receiver s
// to a function and reads a field through it.
func receiverNodeIndex(t *testing.T) graph.Store {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.go"), `package a

type S struct{ n int }

func (s *S) M(x int) int {
	use(s)
	return x + s.n
}

func use(*S) {}
`)
	g := graph.New()
	idx := New(g, newTestRegistry(), config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)
	return g
}

// Given a method that passes its named receiver to a function, when the
// repository is indexed and resolved, then the receiver's dataflow starts at
// the receiver node (arg_of into use), and no edge names unresolved::s.
func TestGoReceiverReadBindsToTheReceiverNode(t *testing.T) {
	g := receiverNodeIndex(t)
	require.NotNil(t, g.GetNode(receiverNodeID))
	var argOf []string
	for _, e := range g.GetOutEdges(receiverNodeID) {
		if e.Kind == graph.EdgeArgOf {
			argOf = append(argOf, e.To)
		}
	}
	assert.Contains(t, argOf, "a.go::use")
	for _, e := range g.AllEdges() {
		assert.NotEqual(t, "unresolved::s", e.From, "%s edge %s -> %s", e.Kind, e.From, e.To)
		assert.NotEqual(t, "unresolved::s", e.To, "%s edge %s -> %s", e.Kind, e.From, e.To)
	}
}

// Given an indexed method with a receiver node, then its signature shape is
// the one it has without the receiver's edges: the receiver is no declared
// parameter.
func TestGoReceiverLeavesTheSignatureShape(t *testing.T) {
	g := receiverNodeIndex(t).(*graph.Graph)
	method := g.GetNode(receiverNodeMethod)
	require.NotNil(t, method)
	require.NotNil(t, g.GetNode(receiverNodeID))
	with := symbolShapeFor(g, method)
	g.RemoveEdgesExact(g.GetOutEdges(receiverNodeID))
	assert.Equal(t, symbolShapeFor(g, method), with)
}

// Given an indexed method with a receiver node and a parameter, then the
// search index takes the receiver exactly as it takes the parameter.
func TestGoReceiverIsSearchableLikeAParam(t *testing.T) {
	g := receiverNodeIndex(t)
	recv, param := g.GetNode(receiverNodeID), g.GetNode(receiverNodeMethod+"#param:x")
	require.NotNil(t, recv)
	require.NotNil(t, param)
	idx := New(graph.New(), newTestRegistry(), config.Default().Index, zap.NewNop())
	assert.True(t, idx.shouldIndexForSearch(param))
	assert.Equal(t, idx.shouldIndexForSearch(param), idx.shouldIndexForSearch(recv))
}
