//go:build darwin || linux

package persistence

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredSelectedSnapshotsBoundFamilyAndKeyWork(t *testing.T) {
	for _, size := range []int{1024, 8192} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			var updates []AuthoredRecord
			for i := 1; i <= size; i++ {
				updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(i), 1, CLIEvent{Verb: "query"}))
			}
			for i := 1; i <= 128; i++ {
				updates = append(updates, authoredTestRecord(t, AuthoredNotes, "other", fmt.Sprint(i), 1, NoteEntry{ID: fmt.Sprint(i)}))
			}
			a := authoredTestRecord(t, AuthoredNotes, "repo", "a", 1, NoteEntry{ID: "a", Body: "first"})
			b := authoredTestRecord(t, AuthoredNotes, "repo", "b", 1, NoteEntry{ID: "b", Body: "second"})
			epoch := authoredTestRecord(t, AuthoredToolSurfaceMeta, "repo", "", 1, AuthoredSessionEpoch{SessionEpoch: 7})
			updates = append(updates, b, a, epoch)
			require.NoError(t, s.Write(updates))
			visits, reads := 0, 0
			s.recordVisited = func() { visits++ }
			s.readFile = func(path string) ([]byte, error) { reads++; return readAuthoredFile(path) }
			_, got, err := s.snapshotAuthored([]authoredRead{{kind: AuthoredNotes, repo: "repo"}})
			require.NoError(t, err)
			require.Equal(t, []AuthoredRecord{a, b}, got)
			require.Equal(t, 2, visits, "a family read must not copy other repos or event history")
			require.Zero(t, reads)
			got[0].Data[0] = '!'
			visits = 0
			_, got, err = s.snapshotAuthored([]authoredRead{{AuthoredNotes, "repo", []string{"a", "absent"}}, {AuthoredToolSurfaceMeta, "repo", []string{""}}})
			require.NoError(t, err)
			require.Equal(t, []AuthoredRecord{a, epoch}, got, "selected data is owned and composite-key ordered")
			require.Equal(t, 2, visits, "a point read must not copy other keys in its own family")
			visits = 0
			_, got, err = s.snapshotAuthored([]authoredRead{{AuthoredNotes, "repo", []string{}}})
			require.NoError(t, err)
			require.Empty(t, got, "an empty key list is not a family scan")
			require.Zero(t, visits)
		})
	}
}

func TestAuthoredSelectedRefreshDecodesOnlyNewObjects(t *testing.T) {
	for _, size := range []int{1024, 8192} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			var updates []AuthoredRecord
			for i := 1; i <= size; i++ {
				updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(i), 1, CLIEvent{Verb: "query"}))
			}
			note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "old"})
			require.NoError(t, s.Write(append(updates, note)))
			peer := startAuthoredPeer(t, filepath.Dir(s.dir), false)
			updates = nil
			for i := size + 1; i <= size+2*maxAuthoredSegmentRecords; i++ {
				updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(i), 1, CLIEvent{Verb: "help"}))
			}
			note = authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "peer"})
			require.False(t, peer.call(t, append(updates, note)...).Conflict)
			objects := map[string]int{}
			visits := 0
			s.recordVisited = func() { visits++ }
			s.readFile = func(path string) ([]byte, error) {
				objects[strings.SplitN(filepath.Base(path), "-", 2)[0]]++
				return readAuthoredFile(path)
			}
			_, got, err := s.snapshotAuthored([]authoredRead{{kind: AuthoredNotes, repo: "repo"}})
			require.NoError(t, err)
			require.Equal(t, []AuthoredRecord{note}, got)
			require.Equal(t, map[string]int{"manifest": 1, "record": 1, "segment": 2}, objects,
				"only the new manifest, changed note and two new event objects are decoded")
			require.Equal(t, 2*maxAuthoredSegmentRecords+2, visits,
				"visit new records and the selected note, never the cached event key lists")
			objects, visits = map[string]int{}, 0
			_, got, err = s.snapshotAuthored([]authoredRead{{kind: AuthoredNotes, repo: "repo"}})
			require.NoError(t, err)
			require.Equal(t, []AuthoredRecord{note}, got)
			require.Empty(t, objects)
			require.Equal(t, 1, visits)
		})
	}
}

func TestAuthoredSelectedRefreshRetriesCleanupAndRefusesMissingObjects(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "one"})
	require.NoError(t, s.Write([]AuthoredRecord{note}))
	peer := startAuthoredPeer(t, filepath.Dir(s.dir), false)
	note = authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "two"})
	require.False(t, peer.call(t, note).Conflict)
	raced := false
	s.readFile = func(path string) ([]byte, error) {
		if !raced && strings.HasPrefix(filepath.Base(path), "manifest-") {
			raced = true
			for revision := uint64(3); revision <= 4; revision++ {
				note = authoredTestRecord(t, AuthoredNotes, "repo", "n", revision, NoteEntry{ID: "n", Body: fmt.Sprint(revision)})
				require.False(t, peer.call(t, note).Conflict)
			}
			_, err := os.Stat(path)
			require.ErrorIs(t, err, os.ErrNotExist, "cleanup removed the reader's selected manifest")
		}
		return readAuthoredFile(path)
	}
	rows, err := s.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Equal(t, []NoteEntry{{ID: "n", Body: "4"}}, rows)
	require.True(t, raced)
	before := s.current
	note = authoredTestRecord(t, AuthoredNotes, "repo", "n", 5, NoteEntry{ID: "n", Body: "five"})
	require.False(t, peer.call(t, note).Conflict)
	pointer, err := readAuthoredPointer(s.dir)
	require.NoError(t, err)
	data, err := readAuthoredFile(filepath.Join(s.dir, "manifest-"+pointer.Active+".json"))
	require.NoError(t, err)
	var manifest authoredManifest
	require.NoError(t, json.Unmarshal(data, &manifest))
	require.NoError(t, os.Remove(filepath.Join(s.dir, "record-"+manifest.Records[0]+".json")))
	misses := 0
	s.readFile = func(path string) ([]byte, error) {
		if strings.HasPrefix(filepath.Base(path), "record-") {
			misses++
		}
		return readAuthoredFile(path)
	}
	type readResult struct {
		rows []NoteEntry
		err  error
	}
	done := make(chan readResult, 1)
	go func() { rows, err := s.LoadNotesRows("repo"); done <- readResult{rows, err} }()
	select {
	case result := <-done:
		require.Nil(t, result.rows, "never return stale, partial or empty success")
		require.ErrorIs(t, result.err, ErrAuthoredMissingObject)
		require.ErrorIs(t, result.err, os.ErrNotExist)
	case <-time.After(time.Second):
		t.Fatal("missing-object refresh exceeded its bounded attempts")
	}
	require.Equal(t, 3, misses)
	require.Equal(t, before, s.current, "a failed refresh leaves the last complete index intact")
	require.Equal(t, uint64(4), s.records[authoredKey{AuthoredNotes, "repo", "n"}].Revision)
}

func TestAuthoredSelectedRefreshRejectsDuplicateAgainstRetainedSegment(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	event := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "query"})
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, s.Write([]AuthoredRecord{event, note}))
	pointer := s.current
	manifest, _ := authoredManifestForTest(t, s)
	duplicate := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 2, CLIEvent{Verb: "help"})
	payload, err := json.Marshal([]AuthoredRecord{duplicate})
	require.NoError(t, err)
	digest := authoredWriteFixture(t, s.dir, "segment", payload)
	manifest.Segments = append(manifest.Segments, authoredSegment{Digest: digest, Count: 1})
	manifest.Revision++
	payload, err = json.Marshal(manifest)
	require.NoError(t, err)
	pointer.Active = authoredWriteFixture(t, s.dir, "manifest", payload)
	pointer.Revision++
	payload, err = json.Marshal(pointer)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, "CURRENT"), payload, 0o600))
	rows, err := s.LoadNotesRows("repo")
	require.Nil(t, rows)
	require.ErrorIs(t, err, ErrAuthoredInvalid)
	require.ErrorContains(t, err, "duplicate authored event")
	require.Equal(t, event, s.records[event.key()])
	require.Equal(t, note, s.records[note.key()])
	require.Equal(t, uint64(1), s.current.Revision)
}

func TestAuthoredSelectedRefreshKeepsRelocatedSegmentIndices(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	var updates []AuthoredRecord
	for i := 1; i <= maxAuthoredSegmentRecords+1; i++ {
		updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(i), 1, CLIEvent{Verb: "query"}))
	}
	require.NoError(t, s.Write(updates))
	manifest, _ := authoredManifestForTest(t, s)
	require.Len(t, manifest.Segments, 2)
	manifest.Segments[0], manifest.Segments[1] = manifest.Segments[1], manifest.Segments[0]
	manifest.Revision++
	data, err := json.Marshal(manifest)
	require.NoError(t, err)
	pointer := s.current
	pointer.Previous = pointer.Active
	pointer.Active = authoredWriteFixture(t, s.dir, "manifest", data)
	pointer.Revision++
	data, err = json.Marshal(pointer)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, "CURRENT"), data, 0o600))
	_, records, err := s.snapshotAuthored([]authoredRead{{AuthoredCLIEvents, "", []string{"1"}}})
	require.NoError(t, err)
	require.Equal(t, []AuthoredRecord{updates[0]}, records)
	require.Equal(t, 1, s.locations[updates[0].key()])
	tombstone := AuthoredRecord{Kind: AuthoredCLIEvents, ID: "1", Revision: 2, Tombstone: true}
	require.NoError(t, s.Write([]AuthoredRecord{tombstone}))
	loaded, err := loadAuthoredSnapshot(s.dir)
	require.NoError(t, err)
	require.Equal(t, tombstone, loaded.records[tombstone.key()])
	require.Len(t, loaded.records, maxAuthoredSegmentRecords+1)
	require.Equal(t, updates[len(updates)-1], loaded.records[updates[len(updates)-1].key()])
}

func TestAuthoredSelectedRefreshRejectsChangedCachedSegmentCount(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	event := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "query"})
	require.NoError(t, s.Write([]AuthoredRecord{event}))
	before := s.current
	manifest, _ := authoredManifestForTest(t, s)
	manifest.Segments[0].Count++
	manifest.Revision++
	data, err := json.Marshal(manifest)
	require.NoError(t, err)
	pointer := s.current
	pointer.Active = authoredWriteFixture(t, s.dir, "manifest", data)
	pointer.Revision++
	data, err = json.Marshal(pointer)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, "CURRENT"), data, 0o600))
	rows, err := s.LoadNotesRows("repo")
	require.Nil(t, rows)
	require.ErrorIs(t, err, ErrAuthoredInvalid)
	require.ErrorContains(t, err, "authored segment count mismatch")
	require.Equal(t, before, s.current)
	require.Equal(t, event, s.records[event.key()])
}
