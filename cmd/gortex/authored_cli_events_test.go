//go:build darwin || linux

package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func TestAuthoredCLIRecorderAndReceiptReaderReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	native, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	var writer cliEventRecorder = native
	require.NoError(t, writer.AddCLIEvent(time.Unix(1, 0), "session", "edit"))
	require.NoError(t, writer.Close())
	native, err = persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	var reader cliEventReader = native
	rows, err := reader.CLIEventsBySession("session")
	require.NoError(t, err)
	require.Equal(t, []persistence.CLIEvent{{TS: time.Unix(1, 0).UTC(), SessionID: "session", Verb: "edit"}}, rows)
	rows, err = reader.CLIEventsBySession("other")
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, reader.Close())
	_, err = reader.CLIEventsSince(time.Time{})
	require.ErrorIs(t, err, persistence.ErrAuthoredClosed)
}
