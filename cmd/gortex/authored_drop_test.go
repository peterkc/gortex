package main

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
)

func TestAuthoredDropRootCLIAlwaysQueuesWithAnOpenOwner(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	owner := persistence.NewAuthoredService(platform.DataDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(persistence.DefaultSidecarPath(platform.DataDir()))
	_, err := records.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	root := &cobra.Command{Use: "gortex"}
	command := &cobra.Command{Use: "search"}
	root.AddCommand(command)
	recordCLIEvent(command, envWithSession("queued"))
	before, err := records.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Empty(t, before, "root CLI wrote synchronously to a running owner")
	status, err := persistence.ReadAccountingQueueStatus(platform.DataDir())
	require.NoError(t, err)
	require.Equal(t, 1, status.Pending)
	_, err = persistence.NewAuthoredDropImporter(platform.DataDir(), records).Import(context.Background(), time.Now())
	require.NoError(t, err)
	after, err := records.CLIEventsBySession("queued")
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, "search", after[0].Verb)
}

func TestAuthoredDropDoctorShowsPendingAndOneQuarantineDiagnostic(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	drop, err := persistence.NewAccountingDrop(persistence.AccountingBatch{CLI: []persistence.CLIEvent{{Verb: "query"}}})
	require.NoError(t, err)
	require.NoError(t, drop.Publish(platform.DataDir()))
	status, err := persistence.ReadAccountingQueueStatus(platform.DataDir())
	require.NoError(t, err)
	var before bytes.Buffer
	printDoctorRuntime(&before, doctorRuntime{AccountingDrops: status})
	require.Contains(t, before.String(), "accounting drops pending    1")
	paths, err := persistence.ResolveAuthoredPaths(platform.DataDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths.DropNew+"/invalid", []byte("evidence"), 0o600))
	owner := persistence.NewAuthoredService(platform.DataDir())
	defer owner.Close()
	records := owner.Sidecar(persistence.DefaultSidecarPath(platform.DataDir()))
	_, err = persistence.NewAuthoredDropImporter(platform.DataDir(), records).Import(context.Background(), time.Now())
	require.NoError(t, err)
	status, err = persistence.ReadAccountingQueueStatus(platform.DataDir())
	require.NoError(t, err)
	var after bytes.Buffer
	printDoctorRuntime(&after, doctorRuntime{AccountingDrops: status})
	require.Equal(t, 1, bytes.Count(after.Bytes(), []byte("accounting drops quarantined")))
	require.Contains(t, after.String(), "accounting drops pending    0")
}
