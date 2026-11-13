//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredEmptyRefreshDropsAllCachedKeysAndRestartsEventAllocation(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, store.UpsertNote("repo", NoteEntry{ID: "note", Body: "old note"}))
	require.NoError(t, store.AddCLIEvent(time.Unix(5, 0), "session", "old cli"))
	require.NoError(t, store.AddSavingsObservation(SavingsEvent{TS: time.Unix(5, 0), Tool: "old savings", Saved: 2}))
	require.NoError(t, store.Close())
	require.NoError(t, os.Rename(filepath.Join(store.dir, "db"), filepath.Join(store.dir, "retained-db")))
	reopened, err := OpenAuthoredStore(store.dir)
	require.Nil(t, reopened)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(store.dir, "db"))
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.Rename(filepath.Join(store.dir, "retained-db"), filepath.Join(store.dir, "db")))
	store = openAuthoredTestStore(t, store.dir)
	require.NoError(t, store.AddCLIEvent(time.Unix(6, 0), "session", "new cli"))
	require.NoError(t, store.AddSavingsObservation(SavingsEvent{TS: time.Unix(6, 0), Tool: "new savings", Saved: 3}))
	_, records, err := store.Snapshot()
	require.NoError(t, err)
	for _, kind := range []AuthoredKind{AuthoredCLIEvents, AuthoredSavingsEvents} {
		var sequence authoredSequence
		require.NoError(t, decodeAuthoredJSON(authoredPrior(records, AuthoredSequences, "", string(kind)).Data, &sequence))
		require.Equal(t, int64(2), sequence.Value)
	}
	notes, err := store.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Equal(t, []NoteEntry{{ID: "note", Body: "old note"}}, notes)
}
