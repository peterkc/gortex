//go:build darwin || linux

package persistence

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredSavingsMatchSQLiteBatchesImportResetAndReopen(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	compare := func() {
		w, wf, wl, err := sqlite.SavingsTotals()
		require.NoError(t, err)
		g, gf, gl, err := native.SavingsTotals()
		require.NoError(t, err)
		require.Equal(t, w, g)
		require.Equal(t, wf, gf)
		require.Equal(t, wl, gl)
		for _, since := range []time.Time{{}, time.Unix(-2, 0), time.Unix(5, 1), time.Unix(10, 0)} {
			we, err := sqlite.SavingsEventsSince(since)
			require.NoError(t, err)
			ge, err := native.SavingsEventsSince(since)
			require.NoError(t, err)
			require.Equal(t, we, ge)
			wt, err := sqlite.SavingsToolTotals(since)
			require.NoError(t, err)
			gt, err := native.SavingsToolTotals(since)
			require.NoError(t, err)
			require.Equal(t, wt, gt)
			wm, err := sqlite.SavingsModelTotals(since)
			require.NoError(t, err)
			gm, err := native.SavingsModelTotals(since)
			require.NoError(t, err)
			require.Equal(t, wm, gm)
			wc, err := sqlite.SavingsClientTotals(since)
			require.NoError(t, err)
			gc, err := native.SavingsClientTotals(since)
			require.NoError(t, err)
			require.Equal(t, wc, gc)
		}
		require.Equal(t, sqlite.SavingsLegacyImportDone(), native.SavingsLegacyImportDone())
	}
	compare()
	require.NoError(t, native.AddSavingsObservations(nil))
	revision, _, err := native.Snapshot()
	require.NoError(t, err)
	require.Zero(t, revision)
	var events []SavingsEvent
	for i := 0; i < 12; i++ {
		event := SavingsEvent{TS: time.Unix(5, 1), SessionID: "s\x00nested", Tool: "z", Repo: "repo", Language: "go", Model: "model", Client: "client", Returned: 3, Saved: 7}
		if i%2 == 0 {
			event.Tool = "a"
		}
		if i == 1 {
			event.TS = time.Unix(-1, 0)
		}
		if i == 2 {
			event.TS = time.Unix(0, 0)
			event.Model = ""
			event.Client = ""
		}
		if i == 3 {
			event.Repo = ""
			event.Language = ""
		}
		events = append(events, event)
	}
	before := append([]SavingsEvent(nil), events...)
	require.NoError(t, sqlite.AddSavingsObservations(events))
	require.NoError(t, native.AddSavingsObservations(events))
	require.Equal(t, before, events)
	revision, _, err = native.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), revision)
	compare()
	late := SavingsEvent{TS: time.Unix(3, 1), Tool: "late", Repo: "repo", Saved: 2, Returned: 1}
	require.NoError(t, sqlite.AddSavingsObservation(late))
	require.NoError(t, native.AddSavingsObservation(late))
	compare()
	buckets := map[string]SavingsTotalsRow{"": {Saved: 100, Returned: 20, Calls: 2}, "repo:legacy": {Saved: 100, Returned: 20, Calls: 2}}
	legacy := []SavingsEvent{{Tool: "legacy", Saved: 100, Returned: 20}}
	for range 2 {
		require.NoError(t, sqlite.ImportLegacySavings(buckets, time.Unix(1, 0), time.Unix(8, 0), legacy))
		require.NoError(t, native.ImportLegacySavings(buckets, time.Unix(1, 0), time.Unix(8, 0), legacy))
		compare()
	}
	require.NoError(t, native.UpsertNote("repo", NoteEntry{ID: "kept"}))
	require.NoError(t, native.AddCLIEvent(time.Unix(1, 0), "s", "kept"))
	require.NoError(t, sqlite.ResetSavings())
	require.NoError(t, native.ResetSavings())
	compare()
	require.True(t, native.SavingsLegacyImportDone())
	notes, err := native.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Len(t, notes, 1)
	cli, err := native.CLIEventsBySession("s")
	require.NoError(t, err)
	require.Len(t, cli, 1)
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	require.NoError(t, sqlite.AddSavingsObservation(late))
	require.NoError(t, native.AddSavingsObservation(late))
	compare()
	_, records, err := native.Snapshot()
	require.NoError(t, err)
	var sequence authoredSequence
	require.NoError(t, decodeAuthoredJSON(authoredPrior(records, AuthoredSequences, "", "savings_events").Data, &sequence))
	require.Equal(t, int64(15), sequence.Value)
}

func TestAuthoredSavingsConstructorClosedNilAndSequenceRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	event := SavingsEvent{TS: time.Unix(1, 0), Tool: "tool"}
	require.ErrorIs(t, s.AddSavingsObservation(event), ErrAuthoredClosed)
	require.NoError(t, s.AddSavingsObservations(nil))
	_, _, _, err = s.SavingsTotals()
	require.ErrorIs(t, err, ErrAuthoredClosed)
	_, err = s.SavingsEventsSince(time.Time{})
	require.ErrorIs(t, err, ErrAuthoredClosed)
	_, err = s.SavingsToolTotals(time.Time{})
	require.ErrorIs(t, err, ErrAuthoredClosed)
	_, err = s.SavingsModelTotals(time.Time{})
	require.ErrorIs(t, err, ErrAuthoredClosed)
	_, err = s.SavingsClientTotals(time.Time{})
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.False(t, s.SavingsLegacyImportDone())
	require.ErrorIs(t, s.ImportLegacySavings(nil, time.Time{}, time.Time{}, nil), ErrAuthoredClosed)
	require.ErrorIs(t, s.ResetSavings(), ErrAuthoredClosed)
	var missing *AuthoredStore
	require.NoError(t, missing.AddSavingsObservation(event))
	require.NoError(t, missing.ResetSavings())
	require.NoError(t, missing.ImportLegacySavings(nil, time.Time{}, time.Time{}, nil))
	require.True(t, missing.SavingsLegacyImportDone())
	rows, first, last, err := missing.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, rows)
	require.True(t, first.IsZero())
	require.True(t, last.IsZero())
	events, err := missing.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Nil(t, events)
	s = openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	sequence := authoredTestRecord(t, AuthoredSequences, "", "savings_events", 1, AuthoredInteger{Value: math.MaxInt64 - 1})
	require.NoError(t, s.Write([]AuthoredRecord{sequence}))
	revision, _, err := s.Snapshot()
	require.NoError(t, err)
	require.ErrorIs(t, s.AddSavingsObservations([]SavingsEvent{event, event}), ErrAuthoredInvalid)
	after, _, err := s.Snapshot()
	require.NoError(t, err)
	require.Equal(t, revision, after)
}
