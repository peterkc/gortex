package savings

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

type blockedOwnedLedger struct {
	*persistence.AuthoredSidecar
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
	commits atomic.Int64
}

func (r *blockedOwnedLedger) AddSavingsObservations(events []persistence.SavingsEvent) error {
	if r.commits.Add(1) == 1 {
		defer close(r.done)
		close(r.entered)
		<-r.release
	}
	return r.AuthoredSidecar.AddSavingsObservations(events)
}

func TestAuthoredOwnerSavingsCloseJoinsTimerAndKeepsSharedHandle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := persistence.NewAuthoredService(t.TempDir())
		t.Cleanup(func() { require.NoError(t, owner.Close()) })
		records := owner.Sidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
		blocked := &blockedOwnedLedger{AuthoredSidecar: records, entered: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{})}
		store := NewWithRecords(blocked)
		store.SetFlushBounds(5*time.Second, 100)
		store.AddObservation(Observation{Tool: "read", Saved: 7, Returned: 3})
		<-time.After(5 * time.Second)
		<-blocked.entered
		flushed := make(chan error, 1)
		go func() { flushed <- store.Flush() }()
		require.NoError(t, <-flushed)
		closed := make(chan error, 1)
		go func() { closed <- store.Close() }()
		synctest.Wait()
		closedEarly := false
		select {
		case err := <-closed:
			closedEarly = true
			t.Errorf("Close did not join the admitted timer: %v", err)
		default:
		}
		close(blocked.release)
		<-blocked.done
		store.owner.users.Wait()
		if !closedEarly {
			require.NoError(t, <-closed)
		}
		require.NoError(t, store.Close())
		require.EqualValues(t, 1, blocked.commits.Load())
		events, err := records.SavingsEventsSince(time.Time{})
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.EqualValues(t, 7, events[0].Saved)
		require.NoError(t, records.UpsertNote("repo", persistence.NoteEntry{ID: "peer", Body: "still open"}))
		store.AddObservation(Observation{Saved: 99})
		require.EqualValues(t, 1, store.dropped.Load())
		require.Zero(t, store.Pending())
		openStoresMu.Lock()
		registered := len(openStores[blocked])
		openStoresMu.Unlock()
		require.Zero(t, registered, "closed borrower retained in shared flush registry")
		require.NoError(t, owner.Close())
		_, err = records.LoadNotesRows("repo")
		require.ErrorIs(t, err, persistence.ErrAuthoredServiceClosed)
	})
}

func TestAuthoredOwnerSavingsCloseFlushesPendingOnlyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := persistence.NewAuthoredService(t.TempDir())
		t.Cleanup(func() { require.NoError(t, owner.Close()) })
		records := owner.Sidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
		store := NewWithRecords(records)
		store.SetFlushBounds(5*time.Second, 100)
		store.AddObservation(Observation{Saved: 9, Returned: 2})
		require.Equal(t, 1, store.Pending())
		require.NoError(t, store.Close())
		require.NoError(t, store.Close())
		<-time.After(10 * time.Second)
		synctest.Wait()
		events, err := records.SavingsEventsSince(time.Time{})
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.EqualValues(t, 9, events[0].Saved)
		require.Zero(t, store.Pending())
	})
}
