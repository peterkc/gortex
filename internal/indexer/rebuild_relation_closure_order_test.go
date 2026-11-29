package indexer

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRebuildRelationClosureWorkerOrder(t *testing.T) {
	src, err := os.ReadFile("rebuild_build_worker.go")
	require.NoError(t, err)
	body := string(src)
	// The contract producer calls the complete tail (which owns the retained
	// framework observers) before the new deduplication turn. Restore clears
	// the private result rows and the coverage check closes the event census.
	start := strings.Index(body, "return reader.withRebuildContractProducer(")
	require.NotEqual(t, -1, start)
	body = body[start:]
	previous := -1
	for _, call := range []string{
		"if err := runTail();",
		"private.FinishRebuildRelationClosures(ctx)",
		"private.RestoreRebuildDeclarations(ctx)",
		"private.CheckRebuildIsolationCoverage(deferred)",
		"private.PrepareRelations(ctx,",
	} {
		i := strings.Index(body, call)
		require.Greater(t, i, previous, call)
		previous = i
	}
	require.Equal(t, 1, strings.Count(body, "private.FinishRebuildRelationClosures(ctx)"))
}
