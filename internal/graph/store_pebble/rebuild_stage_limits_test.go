package store_pebble

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/stretchr/testify/require"
)

func TestPrepareGoldDiffStageTableLimit(t *testing.T) {
	runs := sortedRuns{dir: t.TempDir(), name: "stage", options: headOptions(), format: sstable.TableFormatPebblev4, limit: goldBufferBytes}
	require.NoError(t, runs.add([]byte("A"), []byte("value")))
	finished := false
	// Any changed row needs one table. A zero table budget must refuse
	// before opening one or calling finish.
	paths, err := writeCheckedGoldDiff(t.Context(), nil, &runs, 0, func(row) error { return nil }, func(context.Context) error {
		finished = true
		return nil
	}, nil)
	require.ErrorIs(t, err, ErrStageTableLimit)
	require.ErrorContains(t, err, "at most 0 data tables")
	require.Empty(t, paths)
	require.False(t, finished)
}

func TestReceiverSortedRunIndexByteLimit(t *testing.T) {
	// A one-key Pebble v4 run has 27 index bytes: 3 entry header,
	// 9 separator, 2 block handle, 8 restart and 5 block trailer.
	const oneRunIndexBytes uint64 = 27
	var stats ReceiverMutationStats
	pass := receiverPass{dir: t.TempDir(), limit: 1, options: headOptions(), stats: &stats, indexBytes: oneRunIndexBytes}
	runs := pass.runs("indexes")
	require.NoError(t, runs.add([]byte("A"), []byte("first")))
	require.NoError(t, runs.add([]byte("B"), []byte("second")))
	require.NoError(t, runs.flush())
	require.Len(t, runs.paths, 2)
	for _, path := range runs.paths {
		reader, err := openGoldTable(t.Context(), path, runs.options)
		require.NoError(t, err)
		props, err := reader.ReadPropertiesBlock(t.Context(), nil)
		closeErr := reader.Close()
		require.NoError(t, err)
		require.NoError(t, closeErr)
		require.Equal(t, oneRunIndexBytes, props.IndexSize)
	}
	// Either run fits exactly by itself. Together they must refuse.
	visited := false
	err := pass.merge(t.Context(), runs, func(row) error {
		visited = true
		return nil
	})
	require.ErrorIs(t, err, ErrReceiverMutationInput)
	require.ErrorContains(t, err, "combined sorted run indexes exceed 27 bytes")
	require.False(t, visited)
}
