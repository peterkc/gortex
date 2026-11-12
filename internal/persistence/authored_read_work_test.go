//go:build darwin || linux

package persistence

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredAdaptersBoundReadsAndStrictMutationInputs(t *testing.T) {
	s := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	var updates []AuthoredRecord
	for i := 1; i <= 8192; i++ {
		updates = append(updates, authoredTestRecord(t, AuthoredCLIEvents, "", fmt.Sprint(i), 1, CLIEvent{Verb: "query"}))
		updates = append(updates, authoredTestRecord(t, AuthoredSavingsEvents, "", fmt.Sprint(i), 1, SavingsEvent{Tool: "query"}))
	}
	for i := 1; i <= 64; i++ {
		id := fmt.Sprint(i)
		updates = append(updates,
			authoredTestRecord(t, AuthoredNotebooks, "repo", id, 1, NotebookRow{ID: id}),
			authoredTestRecord(t, AuthoredSuppressions, "repo", id, 1, SuppressionEntry{IdentityKey: id}),
			authoredTestRecord(t, AuthoredSavingsTotals, "", "repo:"+id, 1, SavingsTotalsRow{}))
	}
	updates = append(updates,
		authoredTestRecord(t, AuthoredNotes, "repo", "n", 1, NoteEntry{ID: "n", Body: "note"}),
		authoredTestRecord(t, AuthoredSavingsTotals, "", "", 1, SavingsTotalsRow{Calls: 1}),
		authoredTestRecord(t, AuthoredSavingsMeta, "", "first_seen", 1, AuthoredInteger{Value: 5}),
		authoredTestRecord(t, AuthoredSavingsMeta, "", "last_updated", 1, AuthoredInteger{Value: 7}))
	require.NoError(t, s.Write(updates))
	visits, objects := 0, 0
	s.recordVisited = func() { visits++ }
	s.readFile = func(path string) ([]byte, error) { objects++; return readAuthoredFile(path) }
	check := func(name string, want int, run func()) {
		t.Helper()
		visits, objects = 0, 0
		run()
		require.Equal(t, want, visits, name+": copy only the requested family/key")
		require.Zero(t, objects, name+": unchanged objects must stay cached")
	}
	check("notes", 1, func() {
		rows, err := s.LoadNotesRows("repo")
		require.NoError(t, err)
		require.Equal(t, []NoteEntry{{ID: "n", Body: "note"}}, rows)
	})
	check("notebook point", 1, func() {
		row, ok := s.GetNotebookRow("repo", "32")
		require.True(t, ok)
		require.Equal(t, "32", row.ID)
	})
	check("suppression point", 1, func() {
		row, ok := s.LoadSuppression("repo", "32")
		require.True(t, ok)
		require.Equal(t, "32", row.IdentityKey)
	})
	check("suppression hit publication", 1, func() { require.NoError(t, s.BumpSuppressionHit("repo", "32", time.Unix(5, 0))) })
	check("note replacement", 1, func() { require.NoError(t, s.UpsertNote("repo", NoteEntry{ID: "n", Body: "updated"})) })
	check("CLI append without allocation record", 0, func() { require.NoError(t, s.AddCLIEvent(time.Unix(5, 0), "shared", "help")) })
	check("CLI append with allocation record", 1, func() { require.NoError(t, s.AddCLIEvent(time.Unix(5, 0), "shared", "query")) })
	check("savings batch flush", 3, func() {
		require.NoError(t, s.AddSavingsObservations([]SavingsEvent{{TS: time.Unix(5, 0), Tool: "query", Saved: 3}, {TS: time.Unix(5, 0), Tool: "query", Saved: 7}}))
	})
	check("savings totals", 67, func() {
		rows, first, last, err := s.SavingsTotals()
		require.NoError(t, err)
		require.Len(t, rows, 65)
		require.Equal(t, SavingsTotalsRow{Saved: 10, Calls: 3}, rows[""])
		require.Equal(t, int64(5), first.UnixNano())
		require.Equal(t, int64(5*time.Second), last.UnixNano())
	})
	_, records, err := s.Snapshot()
	require.NoError(t, err)
	for _, kind := range []AuthoredKind{AuthoredCLIEvents, AuthoredSavingsEvents} {
		var sequence authoredSequence
		require.NoError(t, decodeAuthoredJSON(authoredPrior(records, AuthoredSequences, "", string(kind)).Data, &sequence))
		require.Equal(t, int64(8194), sequence.Value, "imported event identities still set the allocation floor")
	}
}
