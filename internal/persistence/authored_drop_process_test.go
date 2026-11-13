package persistence

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredDropProducerProcess(t *testing.T) {
	base := os.Getenv("GORTEX_DROP_PRODUCER_FIXTURE")
	if base == "" {
		return
	} // subprocess-only helper, not a standalone behavior check
	drop, err := NewAccountingDrop(AccountingBatch{
		Savings: []SavingsEvent{{TS: time.Unix(5, 0).UTC(), Tool: "read", Saved: 1, Returned: 2}},
		CLI:     []CLIEvent{{TS: time.Unix(5, 0).UTC(), SessionID: "shared", Verb: "query"}},
	})
	require.NoError(t, err)
	require.NoError(t, drop.Publish(base))
	require.NoError(t, json.NewEncoder(os.Stdout).Encode(drop.WriteID()))
	// The parent kills after publication, not after an orderly test exit.
	var stop string
	_ = json.NewDecoder(os.Stdin).Decode(&stop)
}

func TestAuthoredDropNineKilledProducersAndStartupImport(t *testing.T) {
	base := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	exe, err := os.Executable()
	require.NoError(t, err)
	var children []*exec.Cmd
	var outputs []*json.Decoder
	for range 9 {
		child := exec.CommandContext(ctx, exe, "-test.run=^TestAuthoredDropProducerProcess$")
		child.Env = append(os.Environ(), "GORTEX_DROP_PRODUCER_FIXTURE="+base)
		input, err := child.StdinPipe()
		require.NoError(t, err)
		output, err := child.StdoutPipe()
		require.NoError(t, err)
		child.Stderr = os.Stderr
		require.NoError(t, child.Start())
		children = append(children, child)
		outputs = append(outputs, json.NewDecoder(output))
		t.Cleanup(func() {
			if child.ProcessState == nil {
				_ = child.Process.Kill()
				_ = input.Close()
				_ = child.Wait()
			}
		})
	}
	ids := make(map[string]bool)
	for _, output := range outputs {
		var id string
		require.NoError(t, output.Decode(&id))
		require.False(t, ids[id])
		ids[id] = true
	}
	for _, child := range children {
		require.NoError(t, child.Process.Kill())
		require.Error(t, child.Wait())
	}
	status, err := ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Equal(t, 9, status.Pending, "publication disappeared with killed producers")
	_, err = os.Stat(DefaultSidecarPath(base))
	require.True(t, os.IsNotExist(err), "producer opened a database")
	owner := NewAuthoredService(base)
	records := owner.Sidecar(DefaultSidecarPath(base))
	require.NoError(t, owner.StartAccountingDrops(base, records, nil))
	// Serialize behind the actual owner importer, not an unrelated importer.
	// Either the immediate startup pass or this pass imports all nine files.
	_, err = owner.dropImporter.Import(context.Background(), time.Now())
	require.NoError(t, err)
	require.NoError(t, owner.Close())
	report, err := OpenAuthoredReport(base)
	require.NoError(t, err)
	defer report.Close()
	reopened := report.Records
	totals, _, _, err := reopened.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, SavingsTotalsRow{Saved: 9, Returned: 18, Calls: 9}, totals[""])
	rows, err := reopened.CLIEventsBySession("shared")
	require.NoError(t, err)
	require.Len(t, rows, 9)
	require.Equal(t, time.Unix(5, 0).UTC(), rows[0].TS)
	_, markers, err := reopened.snapshotAuthored([]authoredRead{{kind: AuthoredAccountingDrops}})
	require.NoError(t, err)
	require.Len(t, markers, 9)
}
