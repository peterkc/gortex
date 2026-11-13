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
	for _, boundary := range []string{"before_commit", "after_commit"} {
		t.Run(boundary, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
			event := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "query"})
			failure := errors.New("first publication failed")
			store.engine.fault = func(point string) error {
				if point == boundary {
					return failure
				}
				return nil
			}
			err := store.Write([]AuthoredRecord{note, event})
			require.ErrorIs(t, err, failure)
			if boundary == "after_commit" {
				require.ErrorIs(t, err, ErrAuthoredIndeterminate)
			} else {
				revision, rows, err := store.Snapshot()
				require.NoError(t, err)
				require.Zero(t, revision)
				require.Empty(t, rows)
			}
			_, err = os.Stat(filepath.Join(store.dir, "selection.json"))
			require.NoError(t, err, "fresh initialization remains selected even if the first mutation fails")
			require.NoError(t, store.Close())
			store = openAuthoredTestStore(t, store.dir)
			require.NoError(t, store.Write([]AuthoredRecord{note, event}))
			revision, rows, err := store.Snapshot()
			require.NoError(t, err)
			require.Equal(t, uint64(1), revision)
			require.Len(t, rows, 2)
		})
	}
}

func TestAuthoredStoreRecordOnlyCrashLeftoversAreCleaned(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "db"), 0o700))
	candidate := filepath.Join(dir, "db", "unselected")
	require.NoError(t, os.WriteFile(candidate, []byte("keep"), 0o600))
	store, err := OpenAuthoredStore(dir)
	require.Nil(t, store)
	require.ErrorIs(t, err, ErrAuthoredMissingCurrent)
	kept, err := os.ReadFile(candidate)
	require.NoError(t, err)
	require.Equal(t, "keep", string(kept))
	_, err = os.Stat(filepath.Join(dir, "selection.json"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
