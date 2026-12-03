package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// replaceGateRepo indexes a.go (Target) and b.go (Caller, which calls Target)
// and returns the indexer, its graph and b.go's path.
func replaceGateRepo(t *testing.T) (*Indexer, *graph.Graph, string) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/a\n\ngo 1.22\n")
	writeFile(t, filepath.Join(dir, "a.go"), "package a\n\nfunc Target() int { return 1 }\n")
	b := filepath.Join(dir, "b.go")
	writeFile(t, b, "package a\n\nfunc Caller() int { return Target() }\n")
	g := graph.New()
	idx := newTestIndexer(g)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return idx, g, b
}

// replaceGateSave rewrites b.go with one more function, a structural change,
// keeping its call to Target.
func replaceGateSave(t *testing.T, b string, n int) {
	t.Helper()
	bumpMtime(t, b, "package a\n\nfunc Caller() int { return Target() }\n\nfunc Extra"+string(rune('A'+n))+"() {}\n")
}

// Given an indexed caller file, when it is re-indexed by indexFile and by the
// structural batch, then inside each writer's window (after the eviction,
// before the re-add) the file has no nodes and the gate reports a
// replacement in flight, and afterwards the gate is idle with a new sequence.
func TestStructuralReplaceGateMarksTheWindowOfBothWriters(t *testing.T) {
	idx, g, b := replaceGateRepo(t)
	type seen struct {
		paths []string
		nodes int
		busy  bool
	}
	windows := map[string][]seen{}
	defer SetStructuralReplaceHookForTest(func(writer string, paths []string) {
		_, idle := idx.StructuralReplaceState()
		windows[writer] = append(windows[writer], seen{paths: paths, nodes: len(g.GetFileNodes("b.go")), busy: idle != nil})
	})()

	before, _ := idx.StructuralReplaceState()
	replaceGateSave(t, b, 0)
	require.NoError(t, idx.indexFile(b, false))
	require.Equal(t, []seen{{paths: []string{"b.go"}, nodes: 0, busy: true}}, windows["indexFile"])
	after, idle := idx.StructuralReplaceState()
	assert.Nil(t, idle)
	assert.Equal(t, before+2, after)

	replaceGateSave(t, b, 1)
	_, err := idx.IncrementalReindexPaths(filepath.Dir(b), []string{b})
	require.NoError(t, err)
	require.Equal(t, []seen{{paths: []string{"b.go"}, nodes: 0, busy: true}}, windows["structuralBatch"])
	final, idle := idx.StructuralReplaceState()
	assert.Nil(t, idle)
	assert.Greater(t, final, after)
	assert.NotEmpty(t, g.GetFileNodes("b.go"))
}

// Given a failure inside the window (the hook panics, as AddBatch does on a
// fatal store error), when either writer unwinds through its caller, then the
// gate is idle again: no reader waits on a replacement that will never end.
func TestStructuralReplaceGateEndsWhenAWriterFailsInTheWindow(t *testing.T) {
	for _, writer := range []string{"indexFile", "structuralBatch"} {
		t.Run(writer, func(t *testing.T) {
			idx, _, b := replaceGateRepo(t)
			failed := false
			defer SetStructuralReplaceHookForTest(func(w string, _ []string) {
				if w == writer && !failed {
					failed = true
					panic("store failure inside the window")
				}
			})()
			replaceGateSave(t, b, 0)
			func() {
				defer func() { _ = recover() }()
				if writer == "indexFile" {
					_ = idx.indexFile(b, false)
				} else {
					// The batch the watcher's coordinator runs, called on this
					// goroutine so the failure unwinds here.
					_, _, _, _ = idx.reindexIncrementalFilesBatched([]string{b}, nil, nil, false)
				}
			}()
			require.True(t, failed, "the %s window was reached", writer)
			_, idle := idx.StructuralReplaceState()
			assert.Nil(t, idle, "the gate ended")
		})
	}
}
