//go:build darwin || linux

package savings

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func TestAuthoredSavingsCloseRacesTimerAndFlushWithoutChangingHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	native, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	store := newStoreFromRecords(native)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	peer, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	store.SetFlushBounds(time.Hour, 256)
	store.AddObservation(Observation{Saved: 7, Returned: 3})
	start := make(chan struct{})
	timerReady := make(chan struct{})
	done := make(chan error, 3)
	store.mu.Lock()
	store.flushTimer.Stop()
	store.flushTimer = time.AfterFunc(0, func() {
		close(timerReady)
		<-start
		done <- store.Flush()
	})
	store.mu.Unlock()
	go func() { <-start; done <- store.Flush() }()
	go func() { <-start; done <- store.Close() }()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	select {
	case <-timerReady:
	case <-deadline.C:
		t.Fatal("flush timer did not start")
	}
	close(start)
	for range 3 {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-deadline.C:
			t.Fatal("Close, Flush or timer did not finish")
		}
	}
	require.Same(t, native, store.sc, "concurrent readers retain the immutable ledger handle")
	require.NoError(t, store.Close())
	totals, _, _, err := peer.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, persistence.SavingsTotalsRow{Saved: 7, Returned: 3, Calls: 1}, totals[""])
}

func TestSavingsClosedLedgerCountsDroppedObservation(t *testing.T) {
	for _, sqlite := range []bool{true, false} {
		name := "native"
		if sqlite {
			name = "sqlite"
		}
		t.Run(name, func(t *testing.T) {
			var store *Store
			var err error
			if sqlite {
				store, err = Open(filepath.Join(t.TempDir(), "sidecar.sqlite"))
			} else {
				var native *persistence.AuthoredStore
				native, err = persistence.OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
				if err == nil {
					store = newStoreFromRecords(native)
				}
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			store.SetFlushBounds(time.Hour, 1)
			require.NoError(t, store.Close())
			store.AddObservation(Observation{Saved: 8})
			require.Equal(t, int64(1), store.dropped.Load())
			_, err = store.Snapshot()
			require.Error(t, err, "a closed ledger must not become an in-memory store")
		})
	}
}
