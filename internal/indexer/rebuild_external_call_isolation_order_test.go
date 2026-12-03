package indexer

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// External-call synthesis (#99) must not run while held receipts are live.
// The file stages isolate held links whenever Relations will be published,
// #99 runs only in the private tail, and the worker reaches that tail only
// through runTail, which TestRebuildRelationClosureWorkerOrder pins before
// RestoreRebuildDeclarations.
func TestRebuildExternalCallSynthesisRunsInTheIsolatedTail(t *testing.T) {
	stages, err := os.ReadFile("rebuild_file_stages.go")
	require.NoError(t, err)
	src := string(stages)
	require.Equal(t, 1, strings.Count(src, "private.IsolateRebuildLinks(ctx)"), "the file stages isolate held links")
	publish := strings.Index(src, "if counts.publishRelations {")
	require.NotEqual(t, -1, publish)
	require.Greater(t, strings.Index(src, "private.IsolateRebuildLinks(ctx)"), publish,
		"held links are isolated whenever Relations will be published")

	worker, err := os.ReadFile("rebuild_build_worker.go")
	require.NoError(t, err)
	body := string(worker)
	require.Equal(t, 1, strings.Count(body, "resolver.RunRebuildExternalCallSynthesis("))
	require.Equal(t, 1, strings.Count(body, "idx.runRebuildPrivateTail("))
	start := strings.Index(body, "func (idx *Indexer) runRebuildPrivateTail(")
	require.NotEqual(t, -1, start)
	end := strings.Index(body[start+1:], "\nfunc ")
	require.NotEqual(t, -1, end)
	require.Contains(t, body[start:start+1+end], "resolver.RunRebuildExternalCallSynthesis(",
		"#99 runs only in the private tail")
	runTail := strings.Index(body, "runTail := func() error {")
	require.NotEqual(t, -1, runTail)
	closure := strings.Index(body[runTail:], "\n\t}\n")
	require.NotEqual(t, -1, closure)
	call := strings.Index(body, "idx.runRebuildPrivateTail(")
	require.True(t, call > runTail && call < runTail+closure, "the private tail runs only through runTail")
}
