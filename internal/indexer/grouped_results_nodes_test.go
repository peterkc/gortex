package indexer

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// groupedResultIDs returns the sorted IDs of one file's package variables
// and named-result nodes in r.
func groupedResultIDs(r graph.Reader, path string) []string {
	var out []string
	for _, n := range r.GetFileNodes(path) {
		if n.Kind == graph.KindVariable || n.Kind == graph.KindParam && n.Meta["result"] == true {
			out = append(out, n.ID)
		}
	}
	slices.Sort(out)
	return out
}

// groupedResultsSource is a package var ( ... ) block with the given specs
// and a function F with the given result list.
func groupedResultsSource(specs, results string) string {
	return "package a\n\nvar (\n\t" + strings.ReplaceAll(specs, ";", "\n\t") + "\n)\n\nfunc F() " + results + " { return }\n"
}

// Given a function whose named result out is read before an inner block
// declares its own out, and read again inside that block, when the
// repository is indexed and resolved, then the outer read binds to the
// result node and the inner read to the inner local.
func TestGoNamedResultReadsBindInScope(t *testing.T) {
	g := indexGoSource(t, `package a

func use(string) {}

func F() (out string) {
	use(out)
	if true {
		out := "x"
		use(out)
	}
	return
}
`)
	require.NotNil(t, g.GetNode("a.go::F#param:out"))
	reads := map[int]string{}
	for _, e := range g.GetOutEdges("a.go::F") {
		if e.Kind == graph.EdgeReads && strings.Contains(e.To, "out") {
			reads[e.Line] = e.To
		}
	}
	assert.Equal(t, "a.go::F#param:out", reads[6])
	assert.Equal(t, "a.go::F#local:out@+4", reads[9])
}

// Given an indexed function F(x) with named results and a caller G, then
// F's signature shape is the one it has without the result nodes' edges,
// F's parameter position index holds only x, and G's argument flows into x.
func TestGoNamedResultsLeaveTheFunctionShape(t *testing.T) {
	g := indexGoSource(t, `package a

func F(x int) (n int, err error) {
	n = x
	return
}

func G(k int) int { n, _ := F(k); return n }
`).(*graph.Graph)
	const fn = "a.go::F"
	node := g.GetNode(fn)
	require.NotNil(t, node)
	require.NotNil(t, g.GetNode(fn+"#param:n"))
	assert.Equal(t, map[string]map[int]string{fn: {0: fn + "#param:x"}}, buildParamPositionIndex(g, map[string]struct{}{fn: {}}))
	with := symbolShapeFor(g, node)
	for _, name := range []string{"n", "err"} {
		g.RemoveEdgesExact(g.GetOutEdges(fn + "#param:" + name))
	}
	assert.Equal(t, symbolShapeFor(g, node), with)
	var argOf []string
	for _, e := range g.GetInEdges(fn + "#param:x") {
		if e.Kind == graph.EdgeArgOf {
			argOf = append(argOf, e.From)
		}
	}
	assert.Contains(t, argOf, "a.go::G#param:k")
}

// Given an indexed file with a package var ( ... ) block and a function with
// named results, when a.go is saved with a var renamed, a var added, a
// result renamed and a result added, and then with the results unnamed,
// each save re-indexed through IndexFile or IncrementalReindexPaths on the
// in-memory and SQLite stores, then after each save the package vars and
// result nodes are exactly those of the current source, and no node or edge
// of an earlier one remains.
func TestGoGroupedVarsAndResultsFollowIncrementalSaves(t *testing.T) {
	saves := []struct {
		src  string
		want []string
	}{
		{groupedResultsSource("a = 1;bb int", "(n int)"), []string{"a.go::F#param:n", "a.go::a", "a.go::bb"}},
		{groupedResultsSource("a = 1;bb, c int", "(m int, err error)"), []string{"a.go::F#param:err", "a.go::F#param:m", "a.go::a", "a.go::bb", "a.go::c"}},
		{groupedResultsSource("a = 1", "(int, error)"), []string{"a.go::a"}},
	}
	backends := map[string]func(t *testing.T) (*Indexer, graph.Store){
		"memory": func(t *testing.T) (*Indexer, graph.Store) {
			g := graph.New()
			return newTestIndexer(g), g
		},
		"sqlite": func(t *testing.T) (*Indexer, graph.Store) {
			return newSQLiteIndexer(t)
		},
	}
	for backend, open := range backends {
		for _, path := range []string{"IndexFile", "IncrementalReindexPaths"} {
			t.Run(backend+"/"+path, func(t *testing.T) {
				dir := t.TempDir()
				file := filepath.Join(dir, "a.go")
				writeFile(t, file, groupedResultsSource("a = 1;b int", "(n int)"))
				idx, g := open(t)
				_, err := idx.Index(dir)
				require.NoError(t, err)
				require.Equal(t, []string{"a.go::F#param:n", "a.go::a", "a.go::b"}, groupedResultIDs(g, "a.go"))
				for i, save := range saves {
					bumpMtime(t, file, save.src)
					if path == "IndexFile" {
						require.NoError(t, idx.IndexFile(file))
					} else {
						_, err := idx.IncrementalReindexPaths(dir, []string{file})
						require.NoError(t, err)
					}
					assert.Equal(t, save.want, groupedResultIDs(g, "a.go"), "save %d", i)
					var stale []string
					for _, e := range g.AllEdges() {
						for _, end := range []string{e.From, e.To} {
							if (strings.HasPrefix(end, "a.go::F#param:") || end == "a.go::b") && !slices.Contains(save.want, end) {
								stale = append(stale, string(e.Kind)+" "+e.From+" -> "+e.To)
							}
						}
					}
					assert.Empty(t, stale, "save %d", i)
				}
			})
		}
	}
}

// Given a committed checkout with a package var ( ... ) block and a function
// with a named result, when the working copy renames a var and the result
// and adds one of each, and the working-tree generation is built by the
// edit-delta path, then the composed view holds exactly the package vars and
// result nodes a clean index of the edited tree holds, and nothing is left
// of the old var b or the old result n.
func TestGoGroupedVarsAndResultsFollowEditDelta(t *testing.T) {
	builderIsolateGit(t)
	store := builderOpenStore(t, "grouped")
	repoDir := builderTempDir(t, "checkout-grouped")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	builderWriteTree(t, repoDir, map[string]string{"go.mod": "module example.com/a\n\ngo 1.22\n", "a/a.go": groupedResultsSource("a = 1;b int", "(n int)")})
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-q", "-m", "base")
	builderIndex(t, store, repoDir)
	path := builderGraphPath(builderRepoPrefix, "a/a.go")
	prefix := path + "::"
	require.Equal(t, []string{prefix + "F#param:n", prefix + "a", prefix + "b"}, groupedResultIDs(store, path))

	builder := builderNewBuilder(store)
	h := newDirtyChainBuilder(t, builder, store, repoDir, false)
	builderWriteFile(t, repoDir, "a/a.go", groupedResultsSource("a = 1;bb, c int", "(m int, err error)"))
	id, _, err := builder.BuildDirtyLayer(context.Background(), h.request())
	require.NoError(t, err)
	composed := dirtyChainComposed(t, store, []int64{id})
	clean := builderOpenStore(t, "grouped-clean")
	builderIndex(t, clean, repoDir)

	want := []string{prefix + "F#param:err", prefix + "F#param:m", prefix + "a", prefix + "bb", prefix + "c"}
	assert.Equal(t, want, groupedResultIDs(clean, path))
	assert.Equal(t, want, groupedResultIDs(composed, path))
	for _, old := range []string{prefix + "b", prefix + "F#param:n"} {
		assert.Nil(t, composed.GetNode(old), old)
		assert.Empty(t, composed.GetOutEdges(old), old)
		assert.Empty(t, composed.GetInEdges(old), old)
	}
}
