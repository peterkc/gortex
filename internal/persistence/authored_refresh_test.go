//go:build darwin || linux

package persistence

import (
	"path/filepath"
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
