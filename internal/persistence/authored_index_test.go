//go:build darwin || linux

package persistence

import (
	"fmt"
	"path/filepath"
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
			visits := 0
			s.recordVisited = func() { visits++ }
			_, got, err := s.snapshotAuthored([]authoredRead{{kind: AuthoredNotes, repo: "repo"}})
			require.NoError(t, err)
			require.Equal(t, []AuthoredRecord{a, b}, got)
			require.Equal(t, 2, visits, "a family read must not copy other repos or event history")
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
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	var updates []AuthoredRecord
	for id := 1; id <= 8192; id++ {
		updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(id), 1, CLIEvent{Verb: "query"}))
	}
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "old"})
	require.NoError(t, s.Write(append(updates, note)))
	note = authoredTestRecord(t, AuthoredNotes, "repo", "n", 2, NoteEntry{ID: "n", Body: "peer"})
	require.NoError(t, s.Write([]AuthoredRecord{note}))
	visits := 0
	s.recordVisited = func() { visits++ }
	for range 2 {
		visits = 0
		_, got, err := s.snapshotAuthored([]authoredRead{{kind: AuthoredNotes, repo: "repo"}})
		require.NoError(t, err)
		require.Equal(t, []AuthoredRecord{note}, got)
		require.Equal(t, 1, visits)
	}
}

func TestAuthoredSelectedRefreshRetriesCleanupAndRefusesMissingObjects(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "one"})
	require.NoError(t, s.Write([]AuthoredRecord{note}))
	pinned := s.engine.db.NewSnapshot()
	defer pinned.Close()
	for revision := uint64(2); revision <= 4; revision++ {
		row := authoredTestRecord(t, AuthoredNotes, "repo", "n", revision, NoteEntry{ID: "n", Body: fmt.Sprint(revision)})
		require.NoError(t, s.Write([]AuthoredRecord{row}))
	}
	old, err := s.selectedRecords(pinned, []authoredRead{{kind: AuthoredNotes, repo: "repo"}})
	require.NoError(t, err)
	require.Equal(t, []AuthoredRecord{note}, old)
	rows, err := s.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Equal(t, []NoteEntry{{ID: "n", Body: "4"}}, rows)
}

func TestAuthoredSelectedRefreshRejectsDuplicateAgainstRetainedSegment(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	event := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "query"})
	note := authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n"})
	require.NoError(t, s.Write([]AuthoredRecord{event, note}))
	duplicate := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 2, CLIEvent{Verb: "help"})
	later := duplicate
	later.Revision++
	require.ErrorIs(t, s.Write([]AuthoredRecord{duplicate, later}), ErrAuthoredConflict)
	revision, rows, err := s.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{event, note}, rows)
}

func TestAuthoredSelectedRefreshKeepsRelocatedSegmentIndices(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	var updates []AuthoredRecord
	for id := 1; id <= 1025; id++ {
		updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(id), 1, CLIEvent{Verb: "query"}))
	}
	require.NoError(t, s.Write(updates))
	require.NoError(t, s.Close())
	s = openAuthoredTestStore(t, s.dir)
	_, rows, err := s.snapshotAuthored([]authoredRead{{AuthoredCLIEvents, "", []string{"1"}}})
	require.NoError(t, err)
	require.Equal(t, []AuthoredRecord{updates[0]}, rows)
	tombstone := AuthoredRecord{Kind: AuthoredCLIEvents, ID: "1", Revision: 2, Tombstone: true}
	require.NoError(t, s.Write([]AuthoredRecord{tombstone}))
	require.NoError(t, s.Close())
	s = openAuthoredTestStore(t, s.dir)
	_, rows, err = s.Snapshot()
	require.NoError(t, err)
	found := map[authoredKey]AuthoredRecord{}
	for _, row := range rows {
		found[row.key()] = row
	}
	require.Equal(t, tombstone, found[tombstone.key()])
	require.Len(t, rows, 1025)
	require.Equal(t, updates[len(updates)-1], found[updates[len(updates)-1].key()])
}

func TestAuthoredSelectedRefreshRejectsChangedCachedSegmentCount(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	event := authoredTestRecord(t, AuthoredCLIEvents, "", "1", 1, CLIEvent{Verb: "query"})
	require.NoError(t, s.Write([]AuthoredRecord{event}))
	batch := s.engine.db.NewBatch()
	defer batch.Close()
	require.NoError(t, batch.Set(s.metaKey("max/"+string(AuthoredCLIEvents)), []byte("bad"), nil))
	require.NoError(t, s.engine.commit(batch))
	require.ErrorIs(t, s.AddCLIEvent(time.Unix(5, 0), "s", "new"), ErrAuthoredInvalid)
	revision, rows, err := s.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	require.Equal(t, []AuthoredRecord{event}, rows)
}
