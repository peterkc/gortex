package savings

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
)

func TestAuthoredDropSavingsWriterPublishesWithoutDatabase(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	base := platform.DataDir()
	writer := NewDropWriter()
	writer.SetFlushBounds(time.Hour, 10)
	writer.AddObservation(Observation{SessionID: "s", Repo: "repo", Language: "go", Tool: "read", Model: "m", Client: "c", Saved: 19, Returned: 7})
	writer.AddObservation(Observation{SessionID: "s", Tool: "source", Saved: 23, Returned: 3})
	require.Equal(t, 2, writer.Pending())
	require.ErrorContains(t, writer.Reset(), "start the daemon")
	require.Equal(t, 2, writer.Pending(), "refused reset discarded producer observations")
	require.ErrorContains(t, writer.ImportLegacy("must-not-read"), "start the daemon")
	require.NoError(t, writer.Close())
	require.NoError(t, writer.Close())
	status, err := persistence.ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Equal(t, 1, status.Pending)
	_, err = os.Stat(DefaultDBPath())
	require.True(t, os.IsNotExist(err))
	owner := persistence.NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(DefaultDBPath())
	imported, err := persistence.NewAuthoredDropImporter(base, records).Import(context.Background(), time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, imported.Completed)
	rows, err := records.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "repo", rows[0].Repo)
	require.Equal(t, "m", rows[0].Model)
	require.Equal(t, "c", rows[0].Client)
	totals, _, _, err := records.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, persistence.SavingsTotalsRow{Saved: 42, Returned: 10, Calls: 2}, totals[""])
}

func TestAuthoredDropSavingsFailureIsVisibleWithoutToolFailure(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	paths, err := persistence.ResolveAuthoredPaths(platform.DataDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(paths.Root, 0o700))
	require.NoError(t, os.WriteFile(paths.Root+"/drops", []byte("blocked"), 0o600))
	writer := NewDropWriter()
	writer.SetFlushBounds(time.Hour, 10)
	writer.AddObservation(Observation{Saved: 8}) // best-effort call remains usable
	require.Error(t, writer.Flush())
	require.Equal(t, int64(1), writer.dropped.Load())
	require.NoError(t, writer.Close())
	_, err = os.Stat(DefaultDBPath())
	require.True(t, os.IsNotExist(err))
}
