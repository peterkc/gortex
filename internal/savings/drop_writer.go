package savings

import (
	"errors"
	"time"

	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
)

var errDropWriterReport = errors.New("savings: accounting is queued; start the daemon for authored reports or mutations")

type dropRecords struct{ dataDir string }

// NewDropWriter publishes every non-daemon flush to DataDir/authored/drops.
// It opens no database, imports no legacy files, and joins its timer on Close.
func NewDropWriter() *Store {
	return newStore(&dropRecords{dataDir: platform.DataDir()}, &ledgerOwner{})
}

func (r *dropRecords) AddSavingsObservations(events []persistence.SavingsEvent) error {
	if len(events) == 0 {
		return nil
	}
	drop, err := persistence.NewAccountingDrop(persistence.AccountingBatch{Savings: events})
	if err != nil {
		return err
	}
	return drop.Publish(r.dataDir)
}
func (*dropRecords) Close() error { return nil }
func (*dropRecords) SavingsTotals() (map[string]persistence.SavingsTotalsRow, time.Time, time.Time, error) {
	return nil, time.Time{}, time.Time{}, errDropWriterReport
}
func (*dropRecords) SavingsEventsSince(time.Time) ([]persistence.SavingsEvent, error) {
	return nil, errDropWriterReport
}
func (*dropRecords) SavingsToolTotals(time.Time) ([]persistence.SavingsToolRow, error) {
	return nil, errDropWriterReport
}
func (*dropRecords) SavingsModelTotals(time.Time) ([]persistence.SavingsDimRow, error) {
	return nil, errDropWriterReport
}
func (*dropRecords) SavingsClientTotals(time.Time) ([]persistence.SavingsDimRow, error) {
	return nil, errDropWriterReport
}
func (*dropRecords) SavingsLegacyImportDone() bool { return true }
func (*dropRecords) ImportLegacySavings(map[string]persistence.SavingsTotalsRow, time.Time, time.Time, []persistence.SavingsEvent) error {
	return errDropWriterReport
}
func (*dropRecords) ResetSavings() error { return errDropWriterReport }
