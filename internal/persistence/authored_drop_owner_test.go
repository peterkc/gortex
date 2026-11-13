package persistence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredDropOwnerRecoveryStartsOnceAndCloseJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := t.TempDir()
		drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{Tool: "read", Saved: 41}}})
		require.NoError(t, err)
		require.NoError(t, drop.Publish(base))
		owner := NewAuthoredService(base)
		t.Cleanup(func() { require.NoError(t, owner.Close()) })
		cause := errors.New("initial open refused")
		opens := 0
		owner.open = func(path string) (*SidecarStore, error) { opens++; return nil, cause }
		records := owner.Sidecar(DefaultSidecarPath(base))
		_, err = records.LoadNotesRows("repo")
		require.ErrorIs(t, err, cause)
		require.Equal(t, 1, opens)
		require.ErrorIs(t, owner.StartAccountingDrops(base, records, nil), cause)
		require.Equal(t, 1, opens, "configuration retried the failed initial load")
		require.Nil(t, owner.dropDone)
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
		calls := 0
		owner.dropImporter.records = accountingApplyFunc(func(batch AccountingBatch) error {
			calls++
			close(entered)
			<-release
			return records.ApplyAccounting(batch)
		})
		owner.open = func(path string) (*SidecarStore, error) { opens++; return OpenSidecar(path) }
		require.NoError(t, owner.EnsureAvailable())
		<-entered
		require.Equal(t, 2, opens)
		require.NoError(t, owner.EnsureAvailable())
		done := make(chan error, 1)
		go func() { done <- owner.Close() }()
		// Only channel waits are used here. Mutex blocking is not a durable
		// synctest barrier; the worker is held in a request-owned channel.
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("closed before importer joined: %v", err)
		default:
		}
		releaseOnce.Do(func() { close(release) })
		require.NoError(t, <-done)
		require.Equal(t, 1, calls)
		// Close stopped admission before the held apply, so the drop stays
		// pending rather than claiming import through a closed service.
		status, err := ReadAccountingQueueStatus(base)
		require.NoError(t, err)
		require.Equal(t, 1, status.Pending)
		require.ErrorIs(t, records.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{drop}}), ErrAuthoredServiceClosed)
	})
}

func TestAuthoredDropStartupImportsAndNeverCreatesSelectedDatabase(t *testing.T) {
	base := t.TempDir()
	drop, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{TS: time.Unix(11, 0).UTC(), Verb: "read"}}})
	require.NoError(t, err)
	require.NoError(t, drop.Publish(base))
	owner := NewAuthoredService(base)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(DefaultSidecarPath(base))
	require.NoError(t, records.withSidecar(func(*SidecarStore) error { return nil }))
	// Install the importer before startup with an existing healthy binding.
	owner.mu.Lock()
	owner.dropImporter = NewAuthoredDropImporter(base, records)
	completed := make(chan struct{})
	owner.dropImporter.records = accountingApplyFunc(func(batch AccountingBatch) error {
		err := records.ApplyAccounting(batch)
		close(completed)
		return err
	})
	owner.startDropImporterLocked()
	owner.mu.Unlock()
	<-completed
	require.NoError(t, owner.Close())
	reopened, err := OpenSidecar(DefaultSidecarPath(base))
	require.NoError(t, err)
	defer reopened.Close()
	rows, err := reopened.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, []CLIEvent{{TS: time.Unix(11, 0).UTC(), Verb: "read"}}, rows)
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(paths.DB, "CURRENT"))
	require.True(t, os.IsNotExist(err))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = NewAuthoredDropImporter(base, reopened).Import(ctx, time.Now())
	require.ErrorIs(t, err, context.Canceled)
}

func TestAuthoredDropServingImportsOnControlledTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := t.TempDir()
		owner := NewAuthoredService(base)
		t.Cleanup(func() { require.NoError(t, owner.Close()) })
		records := owner.Sidecar(DefaultSidecarPath(base))
		require.NoError(t, owner.StartAccountingDrops(base, records, nil))
		synctest.Wait() // initial empty scan has finished
		drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{Tool: "read", Saved: 37}}})
		require.NoError(t, err)
		require.NoError(t, drop.Publish(base))
		<-time.After(time.Second)
		synctest.Wait()
		rows, err := records.SavingsEventsSince(time.Time{})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, int64(37), rows[0].Saved)
		status, err := ReadAccountingQueueStatus(base)
		require.NoError(t, err)
		require.Zero(t, status.Pending)
	})
}
