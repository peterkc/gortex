//go:build darwin || linux

package persistence

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

func TestAuthoredStoreEmptyReaderDuringFirstPublication(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	// A separate native handle models another process, not the path cache.
	writer, err := loadAuthoredSnapshot(store.dir)
	require.NoError(t, err)
	writer.lock = flock.New(filepath.Join(store.dir, "LOCK"))
	defer writer.lock.Close()
	writer.syncFile = store.syncFile
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	writer.syncDirectory = func(dir string) error {
		select {
		case <-entered:
		default:
			close(entered)
			<-release
		}
		return syncAuthoredDirectory(dir)
	}
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	go func() { done <- writer.Write([]AuthoredRecord{note}) }()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first manifest not reached")
	}
	revision, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Zero(t, revision)
	require.Empty(t, records)
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not finish")
	}
	revision, records, err = store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{note}, records)
}

func TestAuthoredStoreSharedHoldersReconcileAfterOneCloses(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	a, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	defer a.Close()
	b, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	require.NoError(t, a.Close())
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, b.Write([]AuthoredRecord{note}))
	b.syncDirectory = func(dir string) error {
		raw, err := readAuthoredPointer(dir)
		if err == nil && raw.Revision == 2 {
			return errors.New("pointer directory sync failed")
		}
		return syncAuthoredDirectory(dir)
	}
	note.Revision = 2
	require.ErrorIs(t, b.Write([]AuthoredRecord{note}), ErrAuthoredIndeterminate)
	b.syncDirectory = syncAuthoredDirectory
	c, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, b.Close())
	revision, records, err := c.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(2), revision)
	require.Equal(t, []AuthoredRecord{note}, records)
}

func TestAuthoredStoreMissingCurrentNamesRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	store := openAuthoredTestStore(t, dir)
	require.NoError(t, store.Write([]AuthoredRecord{authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})}))
	require.NoError(t, os.Remove(filepath.Join(dir, "CURRENT")))
	for _, read := range []func() error{func() error { _, _, err := store.Snapshot(); return err }, func() error { return store.Write(nil) }} {
		err := read()
		require.ErrorIs(t, err, ErrAuthoredMissingCurrent)
		require.ErrorContains(t, err, "restore CURRENT from backup")
		require.ErrorContains(t, err, "never completed a write")
		require.False(t, strings.Contains(err.Error(), "open authored store"))
	}
}
