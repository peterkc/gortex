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

func TestAuthoredCLIEventsMatchSQLiteSequenceAndReopen(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	for i := 0; i < 12; i++ {
		ts := time.Unix(5, 1)
		session := "s\x00nested"
		if i == 1 {
			ts = time.Unix(-1, 0)
		}
		if i == 2 {
			ts = time.Unix(0, 0)
		}
		if i == 3 {
			session = "other"
		}
		require.NoError(t, sqlite.AddCLIEvent(ts, session, "verb"))
		require.NoError(t, native.AddCLIEvent(ts, session, "verb"))
	}
	compare := func() {
		for _, since := range []time.Time{{}, time.Unix(-2, 0), time.Unix(5, 1), time.Unix(6, 0)} {
			w, err := sqlite.CLIEventsSince(since)
			require.NoError(t, err)
			g, err := native.CLIEventsSince(since)
			require.NoError(t, err)
			require.Equal(t, w, g)
		}
		for _, session := range []string{"s\x00nested", "other", "missing"} {
			w, err := sqlite.CLIEventsBySession(session)
			require.NoError(t, err)
			g, err := native.CLIEventsBySession(session)
			require.NoError(t, err)
			require.Equal(t, w, g)
		}
	}
	compare()
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	require.NoError(t, sqlite.AddCLIEvent(time.Unix(5, 1), "other", "later"))
	require.NoError(t, native.AddCLIEvent(time.Unix(5, 1), "other", "later"))
	compare()
	before := time.Now()
	require.NoError(t, native.AddCLIEvent(time.Time{}, "clock", "now"))
	after := time.Now()
	rows, err := native.CLIEventsBySession("clock")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.False(t, rows[0].TS.Before(before))
	require.False(t, rows[0].TS.After(after))
}

func TestAuthoredCLIEventsConstructorClosedNilAndSequenceRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = s.CLIEventsSince(time.Time{})
	require.ErrorIs(t, err, ErrAuthoredClosed)
	_, err = s.CLIEventsBySession("s")
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.ErrorIs(t, s.AddCLIEvent(time.Now(), "s", "v"), ErrAuthoredClosed)
	var missing *AuthoredStore
	require.NoError(t, missing.AddCLIEvent(time.Now(), "s", "v"))
	rows, err := missing.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Nil(t, rows)
	rows, err = missing.CLIEventsBySession("s")
	require.NoError(t, err)
	require.Nil(t, rows)
	s = openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	row := authoredTestRecord(t, AuthoredCLIEvents, "", "9", 1, CLIEvent{TS: time.Unix(1, 0), Verb: "imported"})
	require.NoError(t, s.Write([]AuthoredRecord{row}))
	require.NoError(t, s.AddCLIEvent(time.Unix(1, 0), "s", "new"))
	_, records, err := s.Snapshot()
	require.NoError(t, err)
	require.Equal(t, uint64(1), authoredPrior(records, AuthoredCLIEvents, "", "10").Revision)
	seq := authoredTestRecord(t, AuthoredSequences, "", "cli_events", 2, AuthoredInteger{Value: math.MaxInt64})
	require.NoError(t, s.Write([]AuthoredRecord{seq}))
	revision, _, err := s.Snapshot()
	require.NoError(t, err)
	require.ErrorIs(t, s.AddCLIEvent(time.Unix(1, 0), "s", "refused"), ErrAuthoredInvalid)
	after, _, err := s.Snapshot()
	require.NoError(t, err)
	require.Equal(t, revision, after)
}
