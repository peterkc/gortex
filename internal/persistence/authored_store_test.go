//go:build darwin || linux

package persistence

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func authoredTestRecord(t *testing.T, kind AuthoredKind, repoKey, id string, revision uint64, data any) AuthoredRecord {
	t.Helper()
	encoded, err := json.Marshal(authoredTestWire(kind, data))
	require.NoError(t, err)
	return AuthoredRecord{Kind: kind, RepoKey: repoKey, ID: id, Revision: revision, Data: encoded}
}

func openAuthoredTestStore(t *testing.T, dir string) *AuthoredStore {
	t.Helper()
	store, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func authoredAssertNoTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), ".selection-"), entry.Name())
	}
}

func TestAuthoredStoreRecordsRoundTrip(t *testing.T) {
	ts := time.Date(2026, 11, 11, 12, 13, 14, 123456789, time.UTC)
	fixtures := []struct {
		kind AuthoredKind
		repo string
		id   string
		data any
	}{
		{AuthoredNotes, "repo-a", "note-1", NoteEntry{ID: "note-1", Timestamp: ts, UpdatedAt: ts.Add(time.Second), SessionID: "session", ClientName: "client", Body: "decision", SymbolID: "a.go::F", FilePath: "a.go", RepoPrefix: "prefix", WorkspaceID: "workspace", ProjectID: "project", Tags: []string{"a", "b"}, AutoLinks: []string{"b.go::G"}, Pinned: true}},
		{AuthoredMemories, "repo-a", "memory-1", MemoryEntry{ID: "memory-1", Timestamp: ts, UpdatedAt: ts.Add(time.Second), LastAccessed: ts.Add(2 * time.Second), AccessCount: 4, Body: "body", Title: "title", Kind: "decision", Source: "manual", Confidence: 0.75, Importance: 5, AuthorAgent: "agent", SymbolIDs: []string{"a.go::F"}, FilePaths: []string{"a.go"}, AutoLinks: []string{"b.go::G"}, Tags: []string{"tag"}, WorkspaceID: "workspace", ProjectID: "project", RepoPrefix: "prefix", Pinned: true, SupersededBy: "memory-2"}},
		{AuthoredMemories, "repo-a", "memory-2", MemoryEntry{ID: "memory-2", Body: "replacement"}},
		{AuthoredScopes, "", "scope", ScopeRow{Name: "scope", Description: "description", Repos: []string{"prefix"}, Paths: []string{"src"}}},
		{AuthoredNotebooks, "repo-a", "book", NotebookRow{ID: "book", Title: "title", Body: "body", Tags: []string{"tag"}, SymbolIDs: []string{"a.go::F"}, UsedCount: 7, LastUsed: ts, Created: ts.Add(-time.Hour), Updated: ts.Add(-time.Minute)}},
		{AuthoredSuppressions, "repo-a", "finding", SuppressionEntry{IdentityKey: "finding", Rule: "rule", Category: "category", File: "a.go", SymbolID: "a.go::F", Reason: "reason", Author: "author", HitCount: 9, Created: ts, LastHit: ts.Add(time.Second)}},
		{AuthoredPromotedTools, "repo-a", "tool", PromotedToolEntry{Tool: "tool", WorkspaceID: "workspace", PromotedEpoch: 2, LastUsedEpoch: 3, UseCount: 4, UpdatedAt: ts}},
		{AuthoredToolSurfaceMeta, "repo-a", "", AuthoredSessionEpoch{SessionEpoch: 10}},
		{AuthoredSavingsEvents, "", "11", SavingsEvent{TS: ts, SessionID: "session", Tool: "tool", Repo: "prefix", Language: "go", Model: "model", Client: "client", Returned: 13, Saved: 17}},
		{AuthoredSavingsTotals, "", "", SavingsTotalsRow{Saved: 17, Returned: 13, Calls: 1}},
		{AuthoredSavingsMeta, "", "first_seen", AuthoredInteger{Value: ts.UnixNano()}},
		{AuthoredCLIEvents, "", "21", CLIEvent{TS: ts, SessionID: "session", Verb: "query"}},
		{AuthoredCLIEvents, "", "22", CLIEvent{TS: ts, SessionID: "session", Verb: "query"}},
		{AuthoredMigrationMarks, "repo-a", "prefix-symbol-ids", AuthoredMigrationMark{DoneAt: ts.UnixNano()}},
		{AuthoredMigrationMarks, "global", "scopes", AuthoredMigrationMark{DoneAt: ts.UnixNano()}},
		{AuthoredSequences, "", "savings_events", AuthoredInteger{Value: 100}},
		{AuthoredSequences, "", "cli_events", AuthoredInteger{Value: 200}},
		// The same local note ID in another repository is a different identity.
		{AuthoredNotes, "repo-b", "note-1", NoteEntry{ID: "note-1", Body: "other repository"}},
	}
	var updates []AuthoredRecord
	for _, fixture := range fixtures {
		updates = append(updates, authoredTestRecord(t, fixture.kind, fixture.repo, fixture.id, 1, fixture.data))
	}
	dir := filepath.Join(t.TempDir(), "authored")
	store := openAuthoredTestStore(t, dir)
	revision, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Zero(t, revision)
	require.Empty(t, records)
	require.NoError(t, store.Write(nil))
	_, err = os.Stat(filepath.Join(dir, "selection.json"))
	require.NoError(t, err, "fresh identity is selected before first use")
	require.NoError(t, store.Write(updates))
	// A caller must not retain a mutable alias of published bytes.
	updates[0].Data[0] = '!'
	_, owned, err := store.Snapshot()
	require.NoError(t, err)
	require.Len(t, owned, len(fixtures))
	for _, record := range owned {
		require.NotEqual(t, byte('!'), record.Data[0])
	}
	authoredAssertNoTemps(t, dir)
	require.NoError(t, store.Close())
	// Unselected temporary bytes and unrelated evidence never become records.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".selection-interrupted"), []byte("{"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unselected-evidence"), []byte("{"), 0o600))
	store = openAuthoredTestStore(t, dir)
	revision, records, err = store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Len(t, records, len(fixtures))
	byKey := make(map[authoredKey]AuthoredRecord)
	for _, record := range records {
		require.Equal(t, uint64(1), record.Revision)
		require.False(t, record.Tombstone)
		byKey[record.key()] = record
	}
	for _, fixture := range fixtures {
		record, found := byKey[authoredKey{fixture.kind, fixture.repo, fixture.id}]
		require.True(t, found, fixture.id)
		got := reflect.New(reflect.TypeOf(authoredTestWire(fixture.kind, fixture.data)))
		require.NoError(t, json.Unmarshal(record.Data, got.Interface()))
		require.Equal(t, authoredTestWire(fixture.kind, fixture.data), got.Elem().Interface(), fixture.id)
	}
	// Snapshot bytes also belong to their caller, not the store.
	records[0].Data[0] = '!'
	_, reread, err := store.Snapshot()
	require.NoError(t, err)
	require.NotEqual(t, byte('!'), reread[0].Data[0])
}

func TestAuthoredStoreRevisionsAndTombstones(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	store := openAuthoredTestStore(t, dir)
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "original"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	firstPointer, err := os.ReadFile(filepath.Join(dir, "selection.json"))
	require.NoError(t, err)
	// Same revision with different content must still refuse.
	conflicting := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "conflicting"})
	require.ErrorIs(t, store.Write([]AuthoredRecord{conflicting}), ErrAuthoredConflict)
	note.Revision = 3
	require.ErrorIs(t, store.Write([]AuthoredRecord{note}), ErrAuthoredConflict)
	afterRefusal, err := os.ReadFile(filepath.Join(dir, "selection.json"))
	require.NoError(t, err)
	require.Equal(t, firstPointer, afterRefusal)
	tombstone := AuthoredRecord{Kind: AuthoredNotes, RepoKey: "repo", ID: "note", Revision: 2, Tombstone: true}
	require.NoError(t, store.Write([]AuthoredRecord{tombstone}))
	require.NoError(t, store.Close())
	store = openAuthoredTestStore(t, dir)
	revision, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(2), revision)
	require.Equal(t, []AuthoredRecord{tombstone}, records)
	// A deleted ID cannot be recreated at revision one.
	note.Revision = 1
	require.ErrorIs(t, store.Write([]AuthoredRecord{note}), ErrAuthoredConflict)
	note.Revision = 3
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	_, records, err = store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, []AuthoredRecord{note}, records)
}

func TestAuthoredStoreRejectsInvalidRecords(t *testing.T) {
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "retained"})
	cases := []struct {
		name string
		edit func(AuthoredRecord) []AuthoredRecord
		err  error
	}{
		{"unknown field", func(r AuthoredRecord) []AuthoredRecord {
			r.Data = json.RawMessage(`{"ID":"note","future":true}`)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"unknown kind", func(r AuthoredRecord) []AuthoredRecord { r.Kind = "future"; return []AuthoredRecord{r} }, ErrAuthoredInvalid},
		{"zero revision", func(r AuthoredRecord) []AuthoredRecord { r.Revision = 0; return []AuthoredRecord{r} }, ErrAuthoredInvalid},
		{"missing data", func(r AuthoredRecord) []AuthoredRecord { r.Data = nil; return []AuthoredRecord{r} }, ErrAuthoredInvalid},
		{"null data", func(r AuthoredRecord) []AuthoredRecord {
			r.Kind = AuthoredCLIEvents
			r.RepoKey = ""
			r.ID = "1"
			r.Data = json.RawMessage(`null`)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"mismatched ID", func(r AuthoredRecord) []AuthoredRecord { r.ID = "other"; return []AuthoredRecord{r} }, ErrAuthoredInvalid},
		{"trailing JSON", func(r AuthoredRecord) []AuthoredRecord {
			r.Data = append(bytes.Clone(r.Data), []byte(` {}`)...)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"tombstone with data", func(r AuthoredRecord) []AuthoredRecord { r.Tombstone = true; return []AuthoredRecord{r} }, ErrAuthoredInvalid},
		{"global partition", func(r AuthoredRecord) []AuthoredRecord {
			r.Kind = AuthoredCLIEvents
			r.ID = "1"
			r.Data = json.RawMessage(`{}`)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"bad event ID", func(r AuthoredRecord) []AuthoredRecord {
			r.Kind = AuthoredCLIEvents
			r.RepoKey = ""
			r.Data = json.RawMessage(`{}`)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"zero event ID", func(r AuthoredRecord) []AuthoredRecord {
			r.Kind = AuthoredCLIEvents
			r.RepoKey = ""
			r.ID = "0"
			r.Data = json.RawMessage(`{}`)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"noncanonical event ID", func(r AuthoredRecord) []AuthoredRecord {
			r.Kind = AuthoredCLIEvents
			r.RepoKey = ""
			r.ID = "01"
			r.Data = json.RawMessage(`{}`)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"bad epoch key", func(r AuthoredRecord) []AuthoredRecord {
			r.Kind = AuthoredToolSurfaceMeta
			r.Data = json.RawMessage(`{}`)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"unknown sequence", func(r AuthoredRecord) []AuthoredRecord {
			r.Kind = AuthoredSequences
			r.RepoKey = ""
			r.Data = json.RawMessage(`{}`)
			return []AuthoredRecord{r}
		}, ErrAuthoredInvalid},
		{"duplicate update", func(r AuthoredRecord) []AuthoredRecord { next := r; next.Revision++; return []AuthoredRecord{r, next} }, ErrAuthoredConflict},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "authored")
			store := openAuthoredTestStore(t, dir)
			require.NoError(t, store.Write([]AuthoredRecord{note}))
			before, err := os.ReadFile(filepath.Join(dir, "selection.json"))
			require.NoError(t, err)
			update := note
			update.Revision = 2
			require.ErrorIs(t, store.Write(test.edit(update)), test.err)
			after, err := os.ReadFile(filepath.Join(dir, "selection.json"))
			require.NoError(t, err)
			require.Equal(t, before, after)
			revision, records, err := store.Snapshot()
			require.NoError(t, err)
			require.Equal(t, uint64(1), revision)
			require.Equal(t, []AuthoredRecord{note}, records)
			authoredAssertNoTemps(t, dir)
		})
	}
}

func TestAuthoredStoreRejectsCorruptSnapshots(t *testing.T) {
	for _, raw := range []string{`{`, `{"kind":"notes","repo_key":"repo","id":"n","revision":1,"future":1,"data":{"id":"n"}}`, `{"kind":"notes","repo_key":"repo","id":"n","revision":1,"data":{"id":"n","future":1}}`} {
		t.Run(raw, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			good := authoredTestRecord(t, AuthoredNotes, "repo", "good", 1, NoteEntry{ID: "good", Body: "retained"})
			require.NoError(t, store.Write([]AuthoredRecord{good}))
			batch := store.engine.db.NewBatch()
			defer batch.Close()
			require.NoError(t, batch.Set(authoredTuple('r', "", string(AuthoredNotes), "repo", "n"), []byte(raw), nil))
			require.NoError(t, store.engine.commit(batch))
			_, rows, err := store.Snapshot()
			require.Nil(t, rows)
			require.ErrorIs(t, err, ErrAuthoredInvalid)
			rows, err = store.loadAuthored(AuthoredNotes, "repo")
			require.Nil(t, rows)
			require.ErrorIs(t, err, ErrAuthoredInvalid)
		})
	}
}

func TestAuthoredStoreOwnerFailureCleanupAndReopen(t *testing.T) {
	_, err := OpenAuthoredStore("")
	require.ErrorIs(t, err, ErrAuthoredInvalid)
	_, err = OpenAuthoredStore(filepath.Join(t.TempDir(), "missing", "child"))
	require.Error(t, err)
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err = OpenAuthoredStore(file)
	require.Error(t, err)
	dir := filepath.Join(t.TempDir(), "authored")
	store := openAuthoredTestStore(t, dir)
	other, err := OpenAuthoredStore(dir)
	require.NoError(t, err)
	require.Same(t, store, other)
	require.NoError(t, store.Close())
	_, _, err = other.Snapshot()
	require.NoError(t, err)
	require.NoError(t, other.Write(nil))
	require.NoError(t, other.Close())
	require.NoError(t, other.Close())
	_, _, err = store.Snapshot()
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.ErrorIs(t, store.Write(nil), ErrAuthoredClosed)
	openAuthoredTestStore(t, dir)
	authoredAssertNoTemps(t, dir)
}

func TestAuthoredStorePublicationFailureAndReconcile(t *testing.T) {
	for _, boundary := range []string{"before_commit", "after_commit"} {
		t.Run(boundary, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "old"})
			require.NoError(t, store.Write([]AuthoredRecord{note}))
			failure := errors.New("metadata publication refused")
			store.engine.fault = func(point string) error {
				if point == boundary {
					return failure
				}
				return nil
			}
			update := authoredTestRecord(t, AuthoredNotes, "repo", "note", 2, NoteEntry{ID: "note", Body: "new"})
			err := store.Write([]AuthoredRecord{update})
			require.ErrorIs(t, err, failure)
			if boundary == "after_commit" {
				require.ErrorIs(t, err, ErrAuthoredIndeterminate)
				_, _, err = store.Snapshot()
				require.ErrorIs(t, err, ErrAuthoredIndeterminate)
				require.ErrorIs(t, store.Write([]AuthoredRecord{update}), ErrAuthoredIndeterminate)
			} else {
				revision, rows, err := store.Snapshot()
				require.NoError(t, err)
				require.Equal(t, uint64(1), revision)
				require.Equal(t, []AuthoredRecord{note}, rows)
			}
			require.NoError(t, store.Close())
			store = openAuthoredTestStore(t, store.dir)
			revision, rows, err := store.Snapshot()
			require.NoError(t, err)
			if boundary == "after_commit" {
				require.Equal(t, uint64(2), revision)
				require.Equal(t, []AuthoredRecord{update}, rows)
			} else {
				require.Equal(t, uint64(1), revision)
				require.Equal(t, []AuthoredRecord{note}, rows)
			}
		})
	}
}

func TestAuthoredStoreConcurrentExpectedRevision(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{"first", "second"} {
		record := authoredTestRecord(t, AuthoredNotes, "repo", id, 1, NoteEntry{ID: id})
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- store.Write([]AuthoredRecord{record})
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	revision, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(2), revision)
	require.Len(t, records, 2)
}

func TestAuthoredStoreRevisionExhaustion(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	batch := store.engine.db.NewBatch()
	defer batch.Close()
	require.NoError(t, batch.Set(store.metaKey("revision"), binary.BigEndian.AppendUint64(nil, ^uint64(0)), nil))
	require.NoError(t, store.engine.commit(batch))
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note"})
	require.ErrorIs(t, store.Write([]AuthoredRecord{note}), ErrAuthoredConflict)
	revision, rows, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, ^uint64(0), revision)
	require.Empty(t, rows)
}

func TestAuthoredStoreAtomicFileFailures(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "old"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	failure := errors.New("batch preparation failed")
	store.engine.fault = func(point string) error {
		if point == "before_commit" {
			return failure
		}
		return nil
	}
	update := authoredTestRecord(t, AuthoredNotes, "repo", "note", 2, NoteEntry{ID: "note", Body: "new"})
	require.ErrorIs(t, store.Write([]AuthoredRecord{update}), failure)
	require.NoError(t, store.Close())
	store = openAuthoredTestStore(t, store.dir)
	revision, rows, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{note}, rows)
}

func TestAuthoredStoreMissingCurrentRefusesExistingObjects(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "retained"})
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	require.NoError(t, store.Close())
	require.NoError(t, os.Remove(filepath.Join(store.dir, "selection.json")))
	before, err := os.ReadDir(filepath.Join(store.dir, "db"))
	require.NoError(t, err)
	for range 2 {
		reopened, err := OpenAuthoredStore(store.dir)
		require.Nil(t, reopened)
		require.ErrorIs(t, err, ErrAuthoredMissingCurrent)
	}
	after, err := os.ReadDir(filepath.Join(store.dir, "db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAuthoredStoreIdenticalRecordRewriteIsNoOp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	store := openAuthoredTestStore(t, dir)
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "same"})
	require.NoError(t, store.Write([]AuthoredRecord{note, note}))
	pointer, err := os.ReadFile(filepath.Join(dir, "selection.json"))
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.NoError(t, store.Write([]AuthoredRecord{note, note}))
	after, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Equal(t, entries, after)
	pointerAfter, err := os.ReadFile(filepath.Join(dir, "selection.json"))
	require.NoError(t, err)
	require.Equal(t, pointer, pointerAfter)
	conflicting := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "different"})
	require.ErrorIs(t, store.Write([]AuthoredRecord{conflicting}), ErrAuthoredConflict)
	require.NoError(t, store.Close())
	store = openAuthoredTestStore(t, dir)
	require.NoError(t, store.Write([]AuthoredRecord{note}))
	tombstone := AuthoredRecord{Kind: AuthoredNotes, RepoKey: "repo", ID: "note", Revision: 2, Tombstone: true}
	require.NoError(t, store.Write([]AuthoredRecord{tombstone}))
	require.NoError(t, store.Write([]AuthoredRecord{tombstone}))
	revision, records, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(2), revision)
	require.Equal(t, []AuthoredRecord{tombstone}, records)
}

func authoredTestWire(kind AuthoredKind, data any) any {
	switch value := data.(type) {
	case NoteEntry:
		return authoredNoteEntry(value)
	case MemoryEntry:
		return authoredMemoryEntry(value)
	case ScopeRow:
		return authoredScopeRow(value)
	case NotebookRow:
		return authoredNotebookRow(value)
	case SuppressionEntry:
		return authoredSuppressionEntry(value)
	case PromotedToolEntry:
		return authoredPromotedToolEntry(value)
	case SavingsEvent:
		return authoredSavingsEvent(value)
	case SavingsTotalsRow:
		return authoredSavingsTotalsRow(value)
	case CLIEvent:
		return authoredCLIEvent(value)
	case AuthoredInteger:
		if kind == AuthoredSequences {
			return authoredSequence(value)
		}
		return authoredSavingsMeta(value)
	default:
		return data
	}
}

func TestAuthoredStoreBoundedReadWriteAndOwnerErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	store := openAuthoredTestStore(t, dir)
	path := filepath.Join(dir, "oversized")
	file, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, file.Truncate(maxAuthoredFileBytes+1))
	require.NoError(t, file.Close())
	_, err = readAuthoredFile(path)
	require.ErrorIs(t, err, ErrAuthoredInvalid)
	note := authoredTestRecord(t, AuthoredNotes, "repo", "large", 1, NoteEntry{ID: "large", Body: strings.Repeat("x", maxAuthoredFileBytes)})
	require.ErrorIs(t, store.Write([]AuthoredRecord{note}), ErrAuthoredInvalid)
	revision, rows, err := store.Snapshot()
	require.NoError(t, err)
	require.Zero(t, revision)
	require.Empty(t, rows)
	require.NoError(t, os.Rename(path, filepath.Join(dir, "selection.json")))
	require.NoError(t, store.Close())
	_, err = OpenAuthoredStore(dir)
	require.ErrorIs(t, err, ErrAuthoredInvalid)
	blocked := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	_, err = OpenAuthoredStore(blocked)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAuthoredOwnerHeld)
}
func TestAuthoredStoreSnapshotDoesNotWaitForPointerIO(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	note := authoredTestRecord(t, AuthoredNotes, "repo", "note", 1, NoteEntry{ID: "note", Body: "body"})
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	points := 0
	store.engine.fault = func(point string) error {
		points++
		if point == "before_commit" {
			close(entered)
			<-release
		}
		return nil
	}
	go func() { done <- store.Write([]AuthoredRecord{note}) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("native commit not reached")
	}
	snapshot := make(chan error, 1)
	go func() {
		revision, rows, err := store.Snapshot()
		if err == nil && (revision != 0 || len(rows) != 0) {
			err = errors.New("snapshot changed before acknowledgement")
		}
		snapshot <- err
	}()
	select {
	case err := <-snapshot:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Snapshot blocked on metadata I/O")
	}
	once.Do(func() { close(release) })
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("write did not finish")
	}
	require.Equal(t, 2, points)
}

func TestAuthoredStoreSchemaRefusalNamesVersions(t *testing.T) {
	for _, kind := range []string{"selection", "identity"} {
		t.Run(kind, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			selected, err := readAuthoredSelection(AuthoredPaths{Root: store.dir, DB: filepath.Join(store.dir, "db"), Selection: filepath.Join(store.dir, "selection.json")})
			require.NoError(t, err)
			if kind == "identity" {
				raw, err := json.Marshal(authoredDBIdentity{Format: 73, SelectionID: selected.SelectionID, Identity: selected.Authored.Identity, FreshInitID: selected.FreshInitID})
				require.NoError(t, err)
				batch := store.engine.db.NewBatch()
				defer batch.Close()
				require.NoError(t, batch.Set(authoredIdentityKey, raw, nil))
				require.NoError(t, store.engine.commit(batch))
			}
			require.NoError(t, store.Close())
			if kind == "selection" {
				selected.Format = 73
				raw, err := json.Marshal(selected)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(store.dir, "selection.json"), raw, 0o600))
			}
			_, err = OpenAuthoredStore(store.dir)
			require.ErrorIs(t, err, ErrAuthoredInvalid)
			require.Contains(t, err.Error(), "schema 73, supported 1")
		})
	}
}
