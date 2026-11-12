//go:build darwin || linux

package persistence

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthoredStoreFirstFailureCleansOwnObjectsAndCanRetry(t *testing.T) {
	for _, boundary := range []string{"second payload sync", "objects sync", "pointer file sync", "pointer directory sync"} {
		t.Run(boundary, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
			event := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "query"})
			failure := errors.New("first publication failed")
			fileSyncs, dirSyncs := 0, 0
			store.syncFile = func(file *os.File) error {
				fileSyncs++
				if boundary == "second payload sync" && fileSyncs == 2 || boundary == "pointer file sync" && fileSyncs == 4 {
					return failure
				}
				return file.Sync()
			}
			store.syncDirectory = func(path string) error {
				dirSyncs++
				if boundary == "objects sync" && dirSyncs == 1 || boundary == "pointer directory sync" && dirSyncs == 2 {
					return failure
				}
				return syncAuthoredDirectory(path)
			}
			err := store.Write([]AuthoredRecord{note, event})
			require.ErrorIs(t, err, failure)
			if boundary == "pointer directory sync" {
				require.ErrorIs(t, err, ErrAuthoredIndeterminate)
				// Never remove selected data when pointer durability is uncertain.
				pointer, err := readAuthoredPointer(store.dir)
				require.NoError(t, err)
				loaded, err := readAuthoredSnapshotAt(store.dir, pointer)
				require.NoError(t, err)
				require.Len(t, loaded.records, 2)
			} else {
				entries, err := os.ReadDir(store.dir)
				require.NoError(t, err)
				require.Len(t, entries, 1)
				require.Equal(t, "LOCK", entries[0].Name())
				_, err = os.Stat(filepath.Join(store.dir, "CURRENT"))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			require.NoError(t, store.Close())
			store = openAuthoredTestStore(t, store.dir)
			require.NoError(t, store.Write([]AuthoredRecord{note, event}))
			revision, records, err := store.Snapshot()
			require.NoError(t, err)
			require.Equal(t, uint64(1), revision)
			require.Len(t, records, 2)
		})
	}
}

func TestAuthoredStoreRecordOnlyCrashLeftoversAreCleaned(t *testing.T) {
	for _, onOpen := range []bool{true, false} {
		name := "write"
		if onOpen {
			name = "open"
		}
		t.Run(name, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			if onOpen {
				require.NoError(t, store.Close())
			}
			record := authoredWriteFixture(t, store.dir, "record", []byte(`{}`))
			segment := authoredWriteFixture(t, store.dir, "segment", []byte(`[]`))
			require.NoError(t, os.WriteFile(filepath.Join(store.dir, ".authored-interrupted"), []byte(`{`), 0o600))
			if onOpen {
				store = openAuthoredTestStore(t, store.dir)
			} else {
				require.NoError(t, store.Write(nil))
			}
			_, err := os.Stat(filepath.Join(store.dir, "record-"+record+".json"))
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = os.Stat(filepath.Join(store.dir, "segment-"+segment+".json"))
			require.ErrorIs(t, err, os.ErrNotExist)
			authoredAssertNoTemps(t, store.dir)
			revision, records, err := store.Snapshot()
			require.NoError(t, err)
			require.Zero(t, revision)
			require.Empty(t, records)
		})
	}
}
