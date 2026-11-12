//go:build darwin || linux

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func authoredManifestForTest(t *testing.T, store *AuthoredStore) (authoredManifest, []byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(store.dir, "manifest-"+store.current.Active+".json"))
	require.NoError(t, err)
	var manifest authoredManifest
	require.NoError(t, json.Unmarshal(raw, &manifest))
	return manifest, raw
}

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
	manifest, raw := authoredManifestForTest(t, store)
	require.Len(t, manifest.Records, 1, "totals remain snapshot records")
	require.Len(t, manifest.Segments, 98, "100000 events at at most 1024 per segment")
	require.LessOrEqual(t, len(raw), 12000, "manifest growth is segments, not event references")
	var count int
	for _, segment := range manifest.Segments {
		require.Positive(t, segment.Count)
		require.LessOrEqual(t, segment.Count, 1024)
		count += segment.Count
	}
	require.Equal(t, 100000, count)
	// A later flush replaces only its partial tail, never a durable named file.
	first := manifest.Segments[0]
	tail := manifest.Segments[len(manifest.Segments)-1]
	tailPath := filepath.Join(store.dir, "segment-"+tail.Digest+".json")
	before, err := os.ReadFile(tailPath)
	require.NoError(t, err)
	next := authoredTestRecord(t, AuthoredCLIEvents, "", "100001", 1, CLIEvent{Verb: "status"})
	require.NoError(t, store.Write([]AuthoredRecord{next}))
	current, _ := authoredManifestForTest(t, store)
	require.Equal(t, first, current.Segments[0])
	require.NotEqual(t, tail.Digest, current.Segments[len(current.Segments)-1].Digest)
	after, err := os.ReadFile(tailPath)
	require.NoError(t, err)
	require.Equal(t, before, after, "previous CURRENT keeps the exact old immutable tail")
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
	first, _ := authoredManifestForTest(t, store)
	event.Revision = 2
	event.Tombstone = true
	event.Data = nil
	require.NoError(t, store.Write([]AuthoredRecord{event}))
	tombstone, _ := authoredManifestForTest(t, store)
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "one"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	_, err := os.Stat(filepath.Join(store.dir, "segment-"+first.Segments[0].Digest+".json"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(store.dir, "segment-"+tombstone.Segments[0].Digest+".json"))
	require.NoError(t, err)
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
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "one"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	selected := make(chan authoredPointer, 1)
	release := make(chan struct{})
	type result struct {
		store *AuthoredStore
		err   error
	}
	done := make(chan result, 1)
	go func() {
		pointer, err := readAuthoredPointer(store.dir)
		selected <- pointer
		<-release
		if err != nil {
			done <- result{err: err}
			return
		}
		loaded, err := loadAuthoredSnapshotFrom(store.dir, pointer)
		done <- result{loaded, err}
	}()
	var old authoredPointer
	select {
	case old = <-selected:
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not select CURRENT")
	}
	for revision := uint64(2); revision <= 3; revision++ {
		note = authoredTestRecord(t, AuthoredNotes, "repo", "n", revision, NoteEntry{ID: "n", Body: fmt.Sprint(revision)})
		require.NoError(t, store.Write([]AuthoredRecord{note}))
	}
	_, err := os.Stat(filepath.Join(store.dir, "manifest-"+old.Active+".json"))
	require.ErrorIs(t, err, os.ErrNotExist, "cleanup ran after the reader selected its old root")
	close(release)
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Equal(t, uint64(3), got.store.current.Revision)
		require.Equal(t, []AuthoredRecord{note}, authoredSortedRecords(got.store.records))
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not reload after cleanup")
	}
	current := store.current
	manifest, _ := authoredManifestForTest(t, store)
	require.NoError(t, os.Remove(filepath.Join(store.dir, "record-"+manifest.Records[0]+".json")))
	go func() { loaded, err := loadAuthoredSnapshotFrom(store.dir, current); done <- result{loaded, err} }()
	select {
	case got := <-done:
		require.Nil(t, got.store, "never return a partial or empty snapshot")
		require.ErrorIs(t, got.err, ErrAuthoredMissingObject)
		require.ErrorIs(t, got.err, os.ErrNotExist)
	case <-time.After(time.Second):
		t.Fatal("missing-object reader exceeded its bounded attempts")
	}
}

func TestAuthoredStoreCrashAfterPointerProcess(t *testing.T) {
	dir := os.Getenv("GORTEX_AUTHORED_CRASH")
	if dir == "" {
		return
	}
	store, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	store.syncDirectory = func(path string) error {
		if err := syncAuthoredDirectory(path); err != nil {
			return err
		}
		pointer, err := readAuthoredPointer(dir)
		if err != nil {
			return err
		}
		if pointer.Revision == 3 {
			os.Exit(0)
		}
		return nil
	}
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 3, NoteEntry{ID: "n", Body: "durable third"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	t.Fatal("process did not stop after pointer directory sync")
}

func TestAuthoredStoreCrashCleanupResumesOnOpenOrWrite(t *testing.T) {
	for _, onOpen := range []bool{true, false} {
		name := "write"
		if onOpen {
			name = "open"
		}
		t.Run(name, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "first"})
			require.NoError(t, store.Write([]AuthoredRecord{note}))
			first := store.current
			firstManifest, _ := authoredManifestForTest(t, store)
			note = authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "second"})
			require.NoError(t, store.Write([]AuthoredRecord{note}))
			second := store.current
			if onOpen {
				require.NoError(t, store.Close())
			}
			exe, err := os.Executable()
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAuthoredStoreCrashAfterPointerProcess$")
			cmd.Env = append(os.Environ(), "GORTEX_AUTHORED_CRASH="+store.dir)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			// A real process exit leaves obsolete objects, but all selected data is durable.
			_, err = os.Stat(filepath.Join(store.dir, "manifest-"+first.Active+".json"))
			require.NoError(t, err)
			pointer, err := readAuthoredPointer(store.dir)
			require.NoError(t, err)
			require.Equal(t, uint64(3), pointer.Revision)
			require.Equal(t, second.Active, pointer.Previous)
			if onOpen {
				store = openAuthoredTestStore(t, store.dir)
			} else {
				require.NoError(t, store.Write(nil))
			}
			_, err = os.Stat(filepath.Join(store.dir, "manifest-"+first.Active+".json"))
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = os.Stat(filepath.Join(store.dir, "record-"+firstManifest.Records[0]+".json"))
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = os.Stat(filepath.Join(store.dir, "manifest-"+second.Active+".json"))
			require.NoError(t, err)
			revision, records, err := store.Snapshot()
			require.NoError(t, err)
			require.Equal(t, uint64(3), revision)
			require.Len(t, records, 1)
			var got authoredNoteEntry
			require.NoError(t, json.Unmarshal(records[0].Data, &got))
			require.Equal(t, "durable third", got.Body)
			// No-op cleanup remains idempotent and never touches an unrelated file.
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
	for _, name := range []string{"count zero", "count too large", "count mismatch", "missing", "bad digest", "bad JSON", "unknown field", "non-event", "duplicate", "unknown kind", "event as record", "empty pointer"} {
		t.Run(name, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			event := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "query"})
			require.NoError(t, store.Write([]AuthoredRecord{event}))
			manifest, _ := authoredManifestForTest(t, store)
			pointer := store.current
			require.NoError(t, store.Close())
			switch name {
			case "count zero":
				manifest.Segments[0].Count = 0
				manifest.Segments[0].Digest = authoredWriteFixture(t, store.dir, "segment", []byte(`[]`))
			case "count too large":
				manifest.Segments[0].Count = 1025
				var many []AuthoredRecord
				for id := 1; id <= 1025; id++ {
					row := event
					row.ID = fmt.Sprint(id)
					many = append(many, row)
				}
				raw, err := json.Marshal(many)
				require.NoError(t, err)
				manifest.Segments[0].Digest = authoredWriteFixture(t, store.dir, "segment", raw)
			case "count mismatch":
				manifest.Segments[0].Count = 2
			case "missing":
				require.NoError(t, os.Remove(filepath.Join(store.dir, "segment-"+manifest.Segments[0].Digest+".json")))
			case "bad digest":
				manifest.Segments[0].Digest = "../escape"
			case "bad JSON":
				manifest.Segments[0].Digest = authoredWriteFixture(t, store.dir, "segment", []byte("{"))
			case "unknown field":
				manifest.Segments[0].Digest = authoredWriteFixture(t, store.dir, "segment", []byte(`[{"kind":"cli_events","id":"1","revision":1,"future":true,"data":{}}]`))
			case "non-event":
				note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
				raw, err := json.Marshal([]AuthoredRecord{note})
				require.NoError(t, err)
				manifest.Segments[0].Digest = authoredWriteFixture(t, store.dir, "segment", raw)
			case "duplicate":
				manifest.Segments = append(manifest.Segments, manifest.Segments[0])
			case "unknown kind":
				event.Kind = "future"
				raw, err := json.Marshal([]AuthoredRecord{event})
				require.NoError(t, err)
				manifest.Segments[0].Digest = authoredWriteFixture(t, store.dir, "segment", raw)
			case "event as record":
				raw, err := json.Marshal(event)
				require.NoError(t, err)
				manifest.Records = []string{authoredWriteFixture(t, store.dir, "record", raw)}
				manifest.Segments = nil
			}
			raw, err := json.Marshal(manifest)
			require.NoError(t, err)
			pointer.Active = authoredWriteFixture(t, store.dir, "manifest", raw)
			raw, err = json.Marshal(pointer)
			require.NoError(t, err)
			if name == "empty pointer" {
				raw = []byte("{}")
			}
			require.NoError(t, os.WriteFile(filepath.Join(store.dir, "CURRENT"), raw, 0o600))
			opened, err := OpenAuthoredStore(store.dir)
			require.Nil(t, opened)
			if name == "missing" {
				require.ErrorIs(t, err, ErrAuthoredMissingObject)
			} else {
				require.ErrorIs(t, err, ErrAuthoredInvalid)
			}
			after, readErr := os.ReadFile(filepath.Join(store.dir, "CURRENT"))
			require.NoError(t, readErr)
			require.Equal(t, raw, after)
		})
	}
}

func TestAuthoredStoreCleanupFailureNamesCommittedState(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	first := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, store.Write([]AuthoredRecord{first}))
	// Leave a valid orphan before publication. Cleanup reaches its directory sync.
	orphan := authoredWriteFixture(t, store.dir, "record", []byte(`{}`))
	failure := errors.New("cleanup sync failed")
	store.syncDirectory = func(string) error { return failure }
	require.ErrorIs(t, store.Write(nil), failure)
	_, err := os.Stat(filepath.Join(store.dir, "record-"+orphan+".json"))
	require.ErrorIs(t, err, os.ErrNotExist)
	store.syncDirectory = syncAuthoredDirectory
	require.NoError(t, store.Write(nil))
	revision, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{first}, records)
	second := authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "second"})
	require.NoError(t, store.Write([]AuthoredRecord{second}))
	third := authoredTestRecord(t, AuthoredNotes, "repo", "n", 3, NoteEntry{ID: "n", Body: "third"})
	firstData, err := json.Marshal(first)
	require.NoError(t, err)
	store.syncDirectory = func(path string) error {
		pointer, err := readAuthoredPointer(store.dir)
		if err != nil {
			return err
		}
		_, err = os.Stat(filepath.Join(store.dir, "record-"+authoredDigest(firstData)+".json"))
		if pointer.Revision == 3 && errors.Is(err, os.ErrNotExist) {
			return failure
		}
		return syncAuthoredDirectory(path)
	}
	err = store.Write([]AuthoredRecord{third})
	require.ErrorIs(t, err, ErrAuthoredCleanup)
	require.ErrorIs(t, err, failure)
	revision, records, err = store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(3), revision, "cleanup failure does not undo a committed snapshot")
	require.Equal(t, []AuthoredRecord{third}, records)
	store.syncDirectory = syncAuthoredDirectory
	require.NoError(t, store.Write(nil))
}

func TestAuthoredStoreCleanupRejectsUntrustedPreviousManifest(t *testing.T) {
	for _, name := range []string{"malformed JSON", "unknown field", "schema", "record digest", "segment digest"} {
		t.Run(name, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
			require.NoError(t, store.Write([]AuthoredRecord{note}))
			note.Revision = 2
			require.NoError(t, store.Write([]AuthoredRecord{note}))
			pointer := store.current
			require.NoError(t, store.Close())
			previous := authoredManifest{Schema: 1, Revision: 1}
			switch name {
			case "schema":
				previous.Schema = 2
			case "record digest":
				previous.Records = []string{"../escape"}
			case "segment digest":
				previous.Segments = []authoredSegment{{Digest: "../escape", Count: 1}}
			}
			raw, err := json.Marshal(previous)
			require.NoError(t, err)
			if name == "malformed JSON" {
				raw = []byte(`{`)
			}
			if name == "unknown field" {
				raw = []byte(`{"schema":1,"revision":1,"records":[],"future":true}`)
			}
			pointer.Previous = authoredWriteFixture(t, store.dir, "manifest", raw)
			raw, err = json.Marshal(pointer)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(store.dir, "CURRENT"), raw, 0o600))
			before, err := os.ReadDir(store.dir)
			require.NoError(t, err)
			opened, err := OpenAuthoredStore(store.dir)
			require.Nil(t, opened)
			require.ErrorIs(t, err, ErrAuthoredInvalid)
			after, err := os.ReadDir(store.dir)
			require.NoError(t, err)
			require.Equal(t, before, after, "untrusted retention roots must refuse before cleanup removes any object")
			pointerAfter, err := os.ReadFile(filepath.Join(store.dir, "CURRENT"))
			require.NoError(t, err)
			require.Equal(t, raw, pointerAfter)
		})
	}
}
