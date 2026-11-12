//go:build darwin || linux

package persistence

import (
	"errors"
	"fmt"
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

func TestAuthoredStoreWritesReadOnlyChangedObjects(t *testing.T) {
	for _, size := range []int{1024, 8192} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			updates := make([]AuthoredRecord, 0, size)
			for id := 0; id < size; id++ {
				updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(id+1), 1, CLIEvent{Verb: "query"}))
			}
			updates = append(updates,
				authoredTestRecord(t, AuthoredNotes, "repo", "a", 1, NoteEntry{ID: "a"}),
				authoredTestRecord(t, AuthoredNotes, "repo", "b", 1, NoteEntry{ID: "b"}))
			require.NoError(t, store.Write(updates))
			recordMap, locationMap := fmt.Sprintf("%p", store.records), fmt.Sprintf("%p", store.locations)
			reads := 0
			store.readFile = func(path string) ([]byte, error) { reads++; return readAuthoredFile(path) }
			require.NoError(t, store.Write(nil))
			require.Zero(t, reads, "same CURRENT no-op must not reload any immutable object")
			local := authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(size+1), 1, CLIEvent{Verb: "status"})
			require.NoError(t, store.Write([]AuthoredRecord{local}))
			require.Zero(t, reads, "same CURRENT append must use the loaded segment and location map")
			require.Equal(t, recordMap, fmt.Sprintf("%p", store.records), "do not rebuild the record map when CURRENT did not move")
			require.Equal(t, locationMap, fmt.Sprintf("%p", store.locations), "do not rebuild event locations when CURRENT did not move")
			// A separate process changes one segment. Reuse all unchanged digests.
			peer := startAuthoredPeer(t, filepath.Dir(store.dir), false)
			external := authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(size+2), 1, CLIEvent{Verb: "help"})
			reply := peer.call(t, external)
			require.False(t, reply.Conflict)
			another := authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(size+3), 1, CLIEvent{Verb: "query"})
			require.NoError(t, store.Write([]AuthoredRecord{another}))
			require.Equal(t, 2, reads, "one new manifest and one replaced tail, not the old segment JSON")
			revision, records, err := store.Snapshot()
			require.NoError(t, err)
			require.Equal(t, uint64(4), revision)
			require.Len(t, records, size+5)
			require.NoError(t, store.Close())
			reopened, err := OpenAuthoredStore(store.dir)
			require.NoError(t, err)
			defer reopened.Close()
			_, got, err := reopened.Snapshot()
			require.NoError(t, err)
			require.Equal(t, records, got)
		})
	}
}
