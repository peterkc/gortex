//go:build darwin || linux

package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredStoreEventSegmentsBoundManifestAt100k(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	updates := make([]AuthoredRecord, 0, 100001)
	for id := 1; id <= 100000; id++ {
		kind := AuthoredSavingsEvents
		var data any = SavingsEvent{Tool: "query", Repo: "repo", Saved: 17, Returned: 13}
		if id > 50000 {
			kind = AuthoredCLIEvents
			data = CLIEvent{Verb: "query", SessionID: "cli"}
		}
		updates = append(updates, authoredTestRecord(t, kind, "", fmt.Sprint(id), 1, data))
	}
	total := authoredTestRecord(t, AuthoredSavingsTotals, "", "", 1, SavingsTotalsRow{Calls: 50000, Saved: 850000, Returned: 650000})
	updates = append(updates, total)
	require.NoError(t, store.Write(updates))
	selected, err := os.ReadFile(filepath.Join(store.dir, "selection.json"))
	require.NoError(t, err)
	require.LessOrEqual(t, len(selected), 12000, "selection is constant, not one reference per event")
	next := authoredTestRecord(t, AuthoredCLIEvents, "", "100001", 1, CLIEvent{Verb: "status"})
	require.NoError(t, store.Write([]AuthoredRecord{next}))
	after, err := os.ReadFile(filepath.Join(store.dir, "selection.json"))
	require.NoError(t, err)
	require.Equal(t, selected, after)
	require.NoError(t, store.Close())
	store = openAuthoredTestStore(t, store.dir)
	_, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Len(t, records, 100002)
	found := make(map[authoredKey]AuthoredRecord, len(records))
	for _, record := range records {
		found[record.key()] = record
	}
	for _, record := range append(updates, next) {
		require.Equal(t, record, found[record.key()])
	}
}

func TestAuthoredStoreEventReplacementTombstonesAndCleanup(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	event := authoredTestRecord(t, AuthoredSavingsEvents, "", "1", 1, SavingsEvent{Tool: "query", Saved: 7})
	require.NoError(t, store.Write([]AuthoredRecord{event}))
	event.Revision = 2
	event.Tombstone = true
	event.Data = nil
	require.NoError(t, store.Write([]AuthoredRecord{event}))
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "one"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	note = authoredTestRecord(t, AuthoredNotes, "repo", "note", 2, NoteEntry{ID: "note", Body: "two"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	require.NoError(t, store.Close())
	store = openAuthoredTestStore(t, store.dir)
	_, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, []AuthoredRecord{note, event}, records)
	stale := authoredTestRecord(t, AuthoredSavingsEvents, "", "1", 1, SavingsEvent{Tool: "query", Saved: 7})
	require.ErrorIs(t, store.Write([]AuthoredRecord{stale}), ErrAuthoredConflict)
	require.NoError(t, store.Write([]AuthoredRecord{event}))
}

func TestAuthoredStoreReaderReloadsAfterCleanupAndBoundsMissingObjects(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	first := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "one"})
	require.NoError(t, store.Write([]AuthoredRecord{first}))
	pinned := store.engine.db.NewSnapshot()
	defer pinned.Close()
	note := first
	for revision := uint64(2); revision <= 3; revision++ {
		note = authoredTestRecord(t, AuthoredNotes, "repo", "n", revision, NoteEntry{ID: "n", Body: fmt.Sprint(revision)})
		require.NoError(t, store.Write([]AuthoredRecord{note}))
	}
	old, err := store.selectedRecords(pinned, nil)
	require.NoError(t, err)
	require.Equal(t, []AuthoredRecord{first}, old)
	revision, current, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(3), revision)
	require.Equal(t, []AuthoredRecord{note}, current)
}

func TestAuthoredStoreCrashAfterPointerProcess(t *testing.T) {
	dir := os.Getenv("GORTEX_AUTHORED_CRASH")
	if dir == "" {
		return
	}
	store, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	store.engine.fault = func(point string) error {
		if point == "after_commit" {
			os.Exit(0)
		}
		return nil
	}
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 3, NoteEntry{ID: "n", Body: "durable third"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	t.Fatal("process did not stop after native WAL sync")
}

func TestAuthoredStoreCrashCleanupResumesOnOpenOrWrite(t *testing.T) {
	for _, onOpen := range []bool{true, false} {
		t.Run(map[bool]string{true: "open", false: "write"}[onOpen], func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "first"})
			require.NoError(t, store.Write([]AuthoredRecord{note}))
			note = authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "second"})
			require.NoError(t, store.Write([]AuthoredRecord{note}))
			require.NoError(t, store.Close())
			exe, err := os.Executable()
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAuthoredStoreCrashAfterPointerProcess$")
			cmd.Env = append(os.Environ(), "GORTEX_AUTHORED_CRASH="+store.dir)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			store = openAuthoredTestStore(t, store.dir)
			if !onOpen {
				require.NoError(t, store.Write(nil))
			}
			revision, records, err := store.Snapshot()
			require.NoError(t, err)
			require.Equal(t, uint64(3), revision)
			require.Len(t, records, 1)
			var got authoredNoteEntry
			require.NoError(t, json.Unmarshal(records[0].Data, &got))
			require.Equal(t, "durable third", got.Body)
			unrelated := filepath.Join(store.dir, "backup.txt")
			require.NoError(t, os.WriteFile(unrelated, []byte("keep"), 0o600))
			before, err := os.ReadDir(store.dir)
			require.NoError(t, err)
			require.NoError(t, store.Write(nil))
			after, err := os.ReadDir(store.dir)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestAuthoredStoreRejectsMalformedSegments(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	event := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "query"})
	require.NoError(t, store.Write([]AuthoredRecord{event}))
	raw, err := json.Marshal(event)
	require.NoError(t, err)
	batch := store.engine.db.NewBatch()
	defer batch.Close()
	require.NoError(t, batch.Set(authoredTuple('r', "", string(AuthoredCLIEvents), "", "other"), raw, nil))
	require.NoError(t, store.engine.commit(batch))
	rows, err := store.CLIEventsSince(time.Time{})
	require.Nil(t, rows)
	require.ErrorIs(t, err, ErrAuthoredInvalid)
}

func TestAuthoredStoreCleanupFailureNamesCommittedState(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	first := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, store.Write([]AuthoredRecord{first}))
	failure := fmt.Errorf("acknowledgement lost")
	store.engine.fault = func(point string) error {
		if point == "after_commit" {
			return failure
		}
		return nil
	}
	second := authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "second"})
	err := store.Write([]AuthoredRecord{second})
	require.ErrorIs(t, err, ErrAuthoredIndeterminate)
	require.ErrorIs(t, err, failure)
	require.NoError(t, store.Close())
	store = openAuthoredTestStore(t, store.dir)
	revision, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(2), revision)
	require.Equal(t, []AuthoredRecord{second}, records)
	require.NoError(t, store.Write([]AuthoredRecord{second}))
}

func TestAuthoredStoreCleanupRejectsUntrustedPreviousManifest(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	require.NoError(t, store.Close())
	sentinel := filepath.Join(filepath.Dir(store.dir), "keep")
	require.NoError(t, os.WriteFile(sentinel, []byte("unrelated"), 0o600))
	selectedPath := filepath.Join(store.dir, "selection.json")
	raw, err := os.ReadFile(selectedPath)
	require.NoError(t, err)
	raw = append(raw[:len(raw)-1], []byte(`,"previous":"../keep"}`)...)
	require.NoError(t, os.WriteFile(selectedPath, raw, 0o600))
	opened, err := OpenAuthoredStore(store.dir)
	require.Nil(t, opened)
	require.ErrorIs(t, err, ErrAuthoredInvalid)
	kept, err := os.ReadFile(sentinel)
	require.NoError(t, err)
	require.Equal(t, "unrelated", string(kept))
	after, err := os.ReadFile(selectedPath)
	require.NoError(t, err)
	require.Equal(t, raw, after)
}
