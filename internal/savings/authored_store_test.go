//go:build darwin || linux

package savings

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func closeAuthoredLedgerOnce(t *testing.T, store *Store) func() {
	t.Helper()
	closed := false
	closeStore := func() {
		if !closed {
			closed = true
			require.NoError(t, store.Close())
		}
	}
	t.Cleanup(closeStore)
	return closeStore
}

func TestAuthoredSavingsSharedBuffersSurviveHolderCloseAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	native, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	first := newStoreFromRecords(native)
	closeFirst := closeAuthoredLedgerOnce(t, first)
	first.SetFlushBounds(time.Hour, 256)
	peer, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	second := newStoreFromRecords(peer)
	closeSecond := closeAuthoredLedgerOnce(t, second)
	second.SetFlushBounds(time.Hour, 256)
	interval, count := first.FlushBounds()
	require.Equal(t, time.Hour, interval)
	require.Equal(t, 256, count)
	first.AddObservation(Observation{Tool: "a", Saved: 5, Returned: 1})
	second.AddObservation(Observation{Tool: "b", Saved: 7, Returned: 2})
	require.Equal(t, 1, first.Pending())
	require.Equal(t, 1, second.Pending())
	closeFirst()
	require.Zero(t, second.Pending())
	thirdNative, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	third := newStoreFromRecords(thirdNative)
	closeThird := closeAuthoredLedgerOnce(t, third)
	third.SetFlushBounds(time.Hour, 256)
	second.AddObservation(Observation{Tool: "b", Saved: 8, Returned: 3})
	third.AddObservation(Observation{Tool: "c", Saved: 9, Returned: 4})
	snapshot, err := third.Snapshot()
	require.NoError(t, err)
	require.Equal(t, Totals{TokensSaved: 29, TokensReturned: 10, CallsCounted: 4}, snapshot.Totals)
	require.Zero(t, second.Pending())
	require.Zero(t, third.Pending())
	revision, _, err := thirdNative.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(4), revision)
	closeSecond()
	closeThird()
	reopened, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	defer reopened.Close()
	rows, _, _, err := reopened.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, int64(4), rows[""].Calls)
}

func TestAuthoredSavingsConsumerClosedWriteDropsWholeBatch(t *testing.T) {
	native, err := persistence.OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, native.Close())
	store := &Store{sc: native, mem: emptyFile()}
	store.AddObservation(Observation{Saved: 7})
	store.AddObservation(Observation{Saved: 8})
	require.Equal(t, int64(2), store.dropped.Load())
	_, err = store.Snapshot()
	require.ErrorIs(t, err, persistence.ErrAuthoredClosed)
	memory := newStoreFromRecords(nil)
	memory.AddObservation(Observation{Saved: 9})
	snapshot, err := memory.Snapshot()
	require.NoError(t, err)
	require.Equal(t, int64(9), snapshot.Totals.TokensSaved)
	require.NoError(t, memory.Close())
}

func TestAuthoredSavingsRepeatedCloseDoesNotReleasePeer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	native, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	first := newStoreFromRecords(native)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	peer, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	second := newStoreFromRecords(peer)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	require.NoError(t, first.Close())
	require.NoError(t, first.Close())
	second.AddObservation(Observation{Tool: "query", Saved: 3, Returned: 2})
	snapshot, err := second.Snapshot()
	require.NoError(t, err)
	require.Equal(t, Totals{TokensSaved: 3, TokensReturned: 2, CallsCounted: 1}, snapshot.Totals)
	require.Zero(t, second.dropped.Load())
}
