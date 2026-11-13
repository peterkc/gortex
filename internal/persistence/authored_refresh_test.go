//go:build darwin || linux

package persistence

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredStoreEmptyReaderDuringFirstPublication(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	store.engine.fault = func(point string) error {
		if point == "before_commit" {
			close(entered)
			<-release
		}
		return nil
	}
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	go func() { done <- store.Write([]AuthoredRecord{note}) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first batch not reached")
	}
	revision, rows, err := store.Snapshot()
	require.NoError(t, err)
	require.Zero(t, revision)
	require.Empty(t, rows)
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not finish")
	}
	revision, rows, err = store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{note}, rows)
}

func TestAuthoredStoreSharedHoldersReconcileAfterOneCloses(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	a, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	b, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	require.NoError(t, a.Close())
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, b.Write([]AuthoredRecord{note}))
	b.engine.fault = func(point string) error {
		if point == "after_commit" {
			return errors.New("reply lost")
		}
		return nil
	}
	note.Revision = 2
	require.ErrorIs(t, b.Write([]AuthoredRecord{note}), ErrAuthoredIndeterminate)
	c, err := OpenAuthoredStore(dir)
	require.Nil(t, c)
	require.ErrorIs(t, err, ErrAuthoredIndeterminate)
	require.NoError(t, b.Close())
	c = openAuthoredTestStore(t, dir)
	revision, rows, err := c.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(2), revision)
	require.Equal(t, []AuthoredRecord{note}, rows)
}

func TestAuthoredStoreMissingCurrentNamesRecovery(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, store.UpsertNote("repo", NoteEntry{ID: "n"}))
	require.NoError(t, store.Close())
	require.NoError(t, os.Remove(filepath.Join(store.dir, "selection.json")))
	_, err := OpenAuthoredStore(store.dir)
	require.ErrorIs(t, err, ErrAuthoredMissingCurrent)
	require.ErrorContains(t, err, "resume only")
	require.ErrorContains(t, err, "explicit migration")
}

func TestAuthoredStoreWritesReadOnlyChangedObjects(t *testing.T) {
	for _, size := range []int{1024, 8192} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			var updates []AuthoredRecord
			for id := 1; id <= size; id++ {
				updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(id), 1, CLIEvent{Verb: "query"}))
			}
			updates = append(updates,
				authoredTestRecord(t, AuthoredNotes, "repo", "a", 1, NoteEntry{ID: "a"}),
				authoredTestRecord(t, AuthoredNotes, "repo", "b", 1, NoteEntry{ID: "b"}))
			require.NoError(t, store.Write(updates))
			require.NoError(t, store.Write(nil))
			local := authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(size+1), 1, CLIEvent{Verb: "status"})
			require.NoError(t, store.Write([]AuthoredRecord{local}))
			external := authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(size+2), 1, CLIEvent{Verb: "help"})
			require.NoError(t, store.Write([]AuthoredRecord{external}))
			another := authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(size+3), 1, CLIEvent{Verb: "query"})
			require.NoError(t, store.Write([]AuthoredRecord{another}))
			revision, records, err := store.Snapshot()
			require.NoError(t, err)
			require.Equal(t, uint64(4), revision)
			require.Len(t, records, size+5)
			require.NoError(t, store.Close())
			reopened := openAuthoredTestStore(t, store.dir)
			_, got, err := reopened.Snapshot()
			require.NoError(t, err)
			require.Equal(t, records, got)
		})
	}
}

func TestAuthoredStoreOpenReleasesWriterBeforeCachePublication(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	store := openAuthoredTestStore(t, dir)
	lock, err := acquireAuthoredLock(filepath.Join(dir, "db"))
	require.Nil(t, lock)
	require.ErrorIs(t, err, ErrAuthoredOwnerHeld)
	other, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	require.Same(t, store, other)
	require.NoError(t, other.Close())
	lock, err = acquireAuthoredLock(filepath.Join(dir, "db"))
	require.Nil(t, lock)
	require.ErrorIs(t, err, ErrAuthoredOwnerHeld)
	require.NoError(t, store.Close())
	lock, err = acquireAuthoredLock(filepath.Join(dir, "db"))
	require.NoError(t, err)
	require.NoError(t, lock.Close())
}
