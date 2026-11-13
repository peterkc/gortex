package savings

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

type resetFixtureRecords interface {
	ledgerRecords
	ApplyAccounting(persistence.AccountingBatch) error
	CLIEventsSince(time.Time) ([]persistence.CLIEvent, error)
}

func TestAuthoredResetOwnBuffersMarkersAndOlderPendingObservation(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(map[bool]string{false: "sqlite", true: "native"}[native], func(t *testing.T) {

			base := t.TempDir()
			path := persistence.DefaultSidecarPath(base)
			open := func() (resetFixtureRecords, func() error, error) {
				if native {
					owner := persistence.NewAuthoredService(base)
					return owner.Sidecar(path), owner.Close, nil
				}
				records, err := persistence.OpenSidecar(path)
				if err != nil {
					return nil, nil, err
				}
				return records, records.Close, nil
			}
			records, closeRecords, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, closeRecords()) })
			at := time.Unix(1_900_000_000, 0).UTC()
			require.NoError(t, records.ImportLegacySavings(map[string]persistence.SavingsTotalsRow{"": {Saved: 3, Calls: 1}}, at, at, nil))
			require.True(t, records.SavingsLegacyImportDone())
			require.NoError(t, records.AddSavingsObservations([]persistence.SavingsEvent{{TS: at, Tool: "committed", Saved: 5}}))
			imported, err := persistence.NewAccountingDrop(persistence.AccountingBatch{Savings: []persistence.SavingsEvent{{TS: at, Tool: "imported", Saved: 7}}, CLI: []persistence.CLIEvent{{TS: at, Verb: "retained"}}})
			require.NoError(t, err)
			require.NoError(t, imported.Publish(base))
			importer := persistence.NewAuthoredDropImporter(base, records)
			completed, err := importer.Import(context.Background(), at)
			require.NoError(t, err)
			require.Equal(t, 1, completed.Completed)
			// A distinct producer published this observation before reset but it has
			// not reached the ledger. Its older timestamp is not a reset epoch.
			delayedEvent := persistence.SavingsEvent{TS: at.Add(-time.Hour), SessionID: "other-process", Tool: "delayed", Repo: "r", Language: "go", Model: "m", Client: "c", Saved: 11, Returned: 2}
			delayed, err := persistence.NewAccountingDrop(persistence.AccountingBatch{Savings: []persistence.SavingsEvent{delayedEvent}})
			require.NoError(t, err)
			require.NoError(t, delayed.Publish(base))
			require.NoError(t, imported.Publish(base))
			paths, err := persistence.ResolveAuthoredPaths(base)
			require.NoError(t, err)
			entries, err := os.ReadDir(paths.DropNew)
			require.NoError(t, err)
			require.Len(t, entries, 2)
			queued := map[string][]byte{}
			for _, entry := range entries {
				data, err := os.ReadFile(filepath.Join(paths.DropNew, entry.Name()))
				require.NoError(t, err)
				queued[entry.Name()] = data
			}
			own, peer := NewWithRecords(records), NewWithRecords(records)
			t.Cleanup(func() { require.NoError(t, own.Close()); require.NoError(t, peer.Close()) })
			own.AddObservation(Observation{Tool: "own-buffer", Saved: 13})
			peer.AddObservation(Observation{Tool: "same-process-buffer", Saved: 17})
			require.Equal(t, 1, own.Pending())
			require.Equal(t, 1, peer.Pending())
			require.NoError(t, own.Reset())
			require.Zero(t, own.Pending())
			require.Zero(t, peer.Pending())
			totals, first, last, err := records.SavingsTotals()
			require.NoError(t, err)
			require.Empty(t, totals)
			require.True(t, first.IsZero())
			require.True(t, last.IsZero())
			require.True(t, records.SavingsLegacyImportDone())
			events, err := records.SavingsEventsSince(time.Time{})
			require.NoError(t, err)
			require.Empty(t, events)
			for name, before := range queued {
				after, err := os.ReadFile(filepath.Join(paths.DropNew, name))
				require.NoError(t, err)
				require.Equal(t, before, after, "reset must not rewrite or drain other pending observations")
			}
			result, err := importer.Import(context.Background(), at)
			require.NoError(t, err)
			require.Equal(t, 2, result.Completed)
			// D28 / FR-33: this resurrection is the retained SQLite compatibility
			// limit. Do not replace it with drain/discard/epoch filtering.
			events, err = records.SavingsEventsSince(time.Time{})
			require.NoError(t, err)
			require.Equal(t, []persistence.SavingsEvent{delayedEvent}, events)
			totals, first, last, err = records.SavingsTotals()
			require.NoError(t, err)
			require.Equal(t, persistence.SavingsTotalsRow{Saved: 11, Returned: 2, Calls: 1}, totals[""])
			require.Equal(t, delayedEvent.TS, first)
			require.Equal(t, delayedEvent.TS, last)
			cli, err := records.CLIEventsSince(time.Time{})
			require.NoError(t, err)
			require.Len(t, cli, 1)
			require.Equal(t, "retained", cli[0].Verb)
			require.NoError(t, own.Close())
			require.NoError(t, peer.Close())
			require.NoError(t, closeRecords())
			reopened, closeReopened, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, closeReopened()) })
			require.True(t, reopened.SavingsLegacyImportDone())
			require.NoError(t, reopened.ResetSavings())
			require.NoError(t, imported.Publish(base))
			require.NoError(t, delayed.Publish(base))
			result, err = persistence.NewAuthoredDropImporter(base, reopened).Import(context.Background(), at)
			require.NoError(t, err)
			require.Equal(t, 2, result.Completed)
			totals, _, _, err = reopened.SavingsTotals()
			require.NoError(t, err)
			require.Empty(t, totals, "lifetime imported ID/checksum markers survive deletion, reset and restart")
			require.NoError(t, reopened.ImportLegacySavings(map[string]persistence.SavingsTotalsRow{"": {Saved: 999, Calls: 1}}, at, at, nil))
			totals, _, _, err = reopened.SavingsTotals()
			require.NoError(t, err)
			require.Empty(t, totals, "reset also retains legacy migration markers")

		})
	}
}
