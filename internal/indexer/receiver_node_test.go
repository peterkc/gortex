package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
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
	return indexGoSource(t, `package a

type S struct{ n int }

func (s *S) M(x int) int {
	use(s)
	return x + s.n
}

func use(*S) {}
`)
}

// indexGoSource indexes and resolves one Go file a.go on the in-memory graph.
func indexGoSource(t *testing.T, src string) graph.Store {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.go"), src)
	g := graph.New()
	idx := New(g, newTestRegistry(), config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)
	return g
}

// Given a method that passes its named receiver to a function, with no
// closure, when the repository is indexed and resolved, then the receiver's
// dataflow starts at the receiver node (arg_of into use), and no edge names
// unresolved::s. Limit: a closure's capture of a receiver still names
// unresolved::<name>, as a closure's capture of a parameter does.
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

// Given a type T used by a parameter, and methods of T whose receivers are
// named in one source and unnamed in the other, when each is indexed and
// resolved, then find_usages(T) returns the same rows: a receiver adds no
// typed_as row.
func TestGoReceiverNamesLeaveTheTypeUsages(t *testing.T) {
	const src = `package a

type T struct{}

func (%s*T) M() {}

func (%sT) V() {}

func use(x *T) {}
`
	usages := func(named bool) []string {
		recvM, recvV := "", ""
		if named {
			recvM, recvV = "t ", "t "
		}
		g := indexGoSource(t, fmt.Sprintf(src, recvM, recvV))
		var rows []string
		for _, e := range query.NewEngine(g).FindUsages("a.go::T").Edges {
			rows = append(rows, string(e.Kind)+" "+e.From)
		}
		slices.Sort(rows)
		return rows
	}
	named := usages(true)
	assert.Contains(t, named, "typed_as a.go::use#param:x")
	assert.Equal(t, usages(false), named)
}

// Given an indexed method M of S with receiver s, when a.go is saved with
// the receiver renamed to t, unnamed, named s again, and switched from a
// pointer to a value, each save re-indexed through IndexFile or
// IncrementalReindexPaths on the in-memory and SQLite stores, then after each
// save M has exactly the receiver node of the current source, and no node or
// edge of an earlier receiver remains.
func TestGoReceiverNodeFollowsIncrementalSaves(t *testing.T) {
	const method = "a.go::S.M"
	saves := []struct {
		recv, body, want string
	}{
		{"t *S", "t.n", method + "#param:t"},
		{"*S", "0", ""},
		{"s *S", "s.n", method + "#param:s"},
		{"s S", "s.n", method + "#param:s"},
	}
	source := func(recv, body string) string {
		return "package a\n\ntype S struct{ n int }\n\nfunc (" + recv + ") M() int { return " + body + " }\n"
	}
	backends := map[string]func(t *testing.T) (*Indexer, graph.Store){
		"memory": func(t *testing.T) (*Indexer, graph.Store) {
			g := graph.New()
			return newTestIndexer(g), g
		},
		"sqlite": func(t *testing.T) (*Indexer, graph.Store) {
			idx, store := newSQLiteIndexer(t)
			return idx, store
		},
	}
	for backend, open := range backends {
		for _, path := range []string{"IndexFile", "IncrementalReindexPaths"} {
			t.Run(backend+"/"+path, func(t *testing.T) {
				dir := t.TempDir()
				file := filepath.Join(dir, "a.go")
				writeFile(t, file, source("s *S", "s.n"))
				idx, g := open(t)
				_, err := idx.Index(dir)
				require.NoError(t, err)
				require.NotNil(t, g.GetNode(method+"#param:s"))
				for _, save := range saves {
					bumpMtime(t, file, source(save.recv, save.body))
					if path == "IndexFile" {
						require.NoError(t, idx.IndexFile(file))
					} else {
						_, err := idx.IncrementalReindexPaths(dir, []string{file})
						require.NoError(t, err)
					}
					var receivers []string
					for _, n := range g.GetFileNodes("a.go") {
						if n.Kind == graph.KindParam && strings.HasPrefix(n.ID, method+"#") {
							receivers = append(receivers, n.ID)
						}
					}
					var stale []string
					for _, e := range g.AllEdges() {
						for _, end := range []string{e.From, e.To} {
							if strings.HasPrefix(end, method+"#param:") && end != save.want {
								stale = append(stale, string(e.Kind)+" "+e.From+" -> "+e.To)
							}
						}
					}
					if save.want == "" {
						assert.Empty(t, receivers, "receiver %q", save.recv)
					} else {
						assert.Equal(t, []string{save.want}, receivers, "receiver %q", save.recv)
						assert.Equal(t, "S", g.GetNode(save.want).Meta["type"], "receiver %q", save.recv)
					}
					assert.Empty(t, stale, "receiver %q", save.recv)
					for _, id := range []string{method + "#param:s", method + "#param:t"} {
						if id != save.want {
							assert.Nil(t, g.GetNode(id), "receiver %q left %s", save.recv, id)
						}
					}
				}
			})
		}
	}
}
