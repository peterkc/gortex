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
	entries, err := os.ReadDir(store.dir)
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.Name() != "LOCK" {
			require.NoError(t, os.Remove(filepath.Join(store.dir, entry.Name())))
		}
	}
	revision, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Zero(t, revision)
	require.Empty(t, records)
	require.Empty(t, store.records)
	require.Empty(t, store.families)
	require.Empty(t, store.locations)
	require.Empty(t, store.eventMax)
	require.Empty(t, store.objects)
	require.Empty(t, store.segments)
	require.Empty(t, store.segmentKeys)
	require.NoError(t, store.AddCLIEvent(time.Unix(6, 0), "session", "new cli"))
	require.NoError(t, store.AddSavingsObservation(SavingsEvent{TS: time.Unix(6, 0), Tool: "new savings", Saved: 3}))
	revision, records, err = store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(2), revision)
	for _, kind := range []AuthoredKind{AuthoredCLIEvents, AuthoredSavingsEvents} {
		var sequence authoredSequence
		require.NoError(t, decodeAuthoredJSON(authoredPrior(records, AuthoredSequences, "", string(kind)).Data, &sequence))
		require.Equal(t, int64(1), sequence.Value)
		require.Equal(t, int64(1), store.eventMax[kind])
		require.NotZero(t, authoredPrior(records, kind, "", "1").Revision)
	}
	notes, err := store.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Empty(t, notes)
	require.NoError(t, store.Close())
	reopened := openAuthoredTestStore(t, store.dir)
	cli, err := reopened.CLIEventsBySession("session")
	require.NoError(t, err)
	require.Len(t, cli, 1)
	require.Equal(t, "new cli", cli[0].Verb)
	events, err := reopened.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "new savings", events[0].Tool)
}
