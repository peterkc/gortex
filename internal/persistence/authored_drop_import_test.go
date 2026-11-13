package persistence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func accountingFixture(t *testing.T) (string, *SidecarStore) {
	t.Helper()
	base := t.TempDir()
	store, err := OpenSidecar(DefaultSidecarPath(base))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return base, store
}

func TestAuthoredDropGroupedSyncReplayResetAndOrdering(t *testing.T) {
	_, store := accountingFixture(t)
	// The trigger observes the actual reserved physical transaction connection.
	_, err := store.db.Exec(`CREATE TRIGGER require_drop_sync BEFORE INSERT ON accounting_drops BEGIN
        SELECT CASE WHEN (SELECT synchronous FROM pragma_synchronous) != 2 THEN RAISE(ABORT, 'import not FULL') END; END`)
	require.NoError(t, err)
	at := time.Unix(1234, 987).UTC()
	makeDrop := func(label string) AccountingDrop {
		drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{TS: at, SessionID: label, Tool: "read", Repo: "r", Language: "go", Model: "m", Client: "c", Saved: 23, Returned: 7}}, CLI: []CLIEvent{{TS: at, SessionID: label, Verb: label}}})
		require.NoError(t, err)
		return drop
	}
	first, second := makeDrop("first"), makeDrop("second")
	require.Less(t, first.WriteID(), second.WriteID())
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{second, first}}))
	require.Equal(t, int64(1), store.SavingsCommitCount())
	savings, err := store.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second"}, []string{savings[0].SessionID, savings[1].SessionID})
	require.Equal(t, first.content.Savings[0], savings[0])
	cli, err := store.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second"}, []string{cli[0].Verb, cli[1].Verb})
	require.Equal(t, first.content.CLI[0], cli[0])
	// Replay has no record/totals effect, including after reset.
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first, second}}))
	totals, earliest, latest, err := store.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, SavingsTotalsRow{Saved: 46, Returned: 14, Calls: 2}, totals[""])
	require.Equal(t, at, earliest)
	require.Equal(t, at, latest)
	require.NoError(t, store.ResetSavings())
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first}}))
	after, _, _, err := store.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, after)
	var markers, ordering int
	require.NoError(t, store.db.QueryRow(`SELECT COUNT(*) FROM accounting_drops`).Scan(&markers))
	require.Equal(t, 2, markers)
	require.NoError(t, store.db.QueryRow(`SELECT COUNT(*) FROM accounting_event_ids WHERE kind='savings'`).Scan(&ordering))
	require.Zero(t, ordering)
	// The connection-local NORMAL policy is restored for ordinary callers.
	var mode int
	require.NoError(t, store.db.QueryRow(`PRAGMA synchronous`).Scan(&mode))
	require.Equal(t, 1, mode)
}

func TestAuthoredDropConflictingMarkerRollsBackWholeGroup(t *testing.T) {
	_, store := accountingFixture(t)
	first, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "old"}}})
	require.NoError(t, err)
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first}}))
	content := first.content
	content.CLI = []CLIEvent{{TS: first.content.CLI[0].TS, Verb: "conflict"}}
	conflict, err := encodeAccountingDrop(content)
	require.NoError(t, err)
	distinct, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "new"}}})
	require.NoError(t, err)
	err = store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{distinct, conflict}})
	var cause *AccountingDropConflictError
	require.ErrorAs(t, err, &cause)
	require.Equal(t, first.WriteID(), cause.WriteID)
	rows, err := store.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "old", rows[0].Verb)
	var markers int
	require.NoError(t, store.db.QueryRow(`SELECT COUNT(*) FROM accounting_drops`).Scan(&markers))
	require.Equal(t, 1, markers)
}

func TestAuthoredDropImportQuarantineCountsCleanupAndRepublish(t *testing.T) {
	base, store := accountingFixture(t)
	drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{Tool: "read", Saved: 5}}})
	require.NoError(t, err)
	require.NoError(t, drop.Publish(base))
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(paths.DropNew, "truncated"), []byte(`{`), 0o600))
	outside := filepath.Join(t.TempDir(), "evidence")
	require.NoError(t, os.WriteFile(outside, []byte("untouched"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(paths.DropNew, "link")))
	nested := filepath.Join(paths.DropNew, "nested")
	require.NoError(t, os.Mkdir(nested, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "keep"), []byte("nested"), 0o600))
	now := time.Unix(1_800_000_000, 0)
	for name, age := range map[string]time.Duration{"old": 36*time.Hour + time.Second, "boundary": 36 * time.Hour, "active": 1 * time.Minute} {
		path := filepath.Join(paths.DropTmp, name)
		require.NoError(t, os.WriteFile(path, []byte("partial"), 0o600))
		require.NoError(t, os.Chtimes(path, now.Add(-age), now.Add(-age)))
	}
	status, err := ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Equal(t, 4, status.Pending)
	importer := NewAuthoredDropImporter(base, store)
	result, err := importer.Import(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, AccountingImportResult{Completed: 1, Quarantined: 3, RemovedTemporary: 1}, result)
	data, err := os.ReadFile(outside)
	require.NoError(t, err)
	require.Equal(t, "untouched", string(data))
	for _, name := range []string{"boundary", "active"} {
		_, err := os.Stat(filepath.Join(paths.DropTmp, name))
		require.NoError(t, err)
	}
	status, err = ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Zero(t, status.Pending)
	require.Equal(t, 3, status.Quarantined)
	require.Contains(t, status.Diagnostic, "3 accounting drops quarantined")
	slots, err := os.ReadDir(paths.DropBad)
	require.NoError(t, err)
	for _, slot := range slots {
		_, err := os.Lstat(filepath.Join(paths.DropBad, slot.Name(), "entry"))
		require.NoError(t, err)
	}
	again, err := importer.Import(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, AccountingImportResult{}, again)
	require.NoError(t, drop.Publish(base))
	replayed, err := NewAuthoredDropImporter(base, store).Import(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, 1, replayed.Completed)
	totals, _, _, err := store.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, int64(1), totals[""].Calls)
}

type accountingApplyFunc func(AccountingBatch) error

func (f accountingApplyFunc) ApplyAccounting(batch AccountingBatch) error { return f(batch) }

func TestAuthoredDropUncertainCommitBlocksUntilOwnerReconciliation(t *testing.T) {
	base, store := accountingFixture(t)
	drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{Tool: "read", Saved: 31}}})
	require.NoError(t, err)
	require.NoError(t, drop.Publish(base))
	calls := 0
	importer := NewAuthoredDropImporter(base, accountingApplyFunc(func(batch AccountingBatch) error {
		calls++
		require.NoError(t, store.ApplyAccounting(batch))
		return errors.Join(ErrAccountingCommitUncertain, errors.New("lost commit reply"))
	}))
	result, err := importer.Import(context.Background(), time.Now())
	require.ErrorIs(t, err, ErrAccountingCommitUncertain)
	require.Zero(t, result.Completed)
	_, err = importer.Import(context.Background(), time.Now())
	require.ErrorIs(t, err, ErrAccountingCommitUncertain)
	require.Equal(t, 1, calls)
	require.NoError(t, store.Close())
	reopened, err := OpenSidecar(DefaultSidecarPath(base))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	result, err = NewAuthoredDropImporter(base, reopened).Import(context.Background(), time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, result.Completed)
	totals, _, _, err := reopened.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, SavingsTotalsRow{Saved: 31, Calls: 1}, totals[""])
}

func TestAuthoredDropQuarantineRenameFailurePreservesOriginal(t *testing.T) {
	base, store := accountingFixture(t)
	valid, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "read"}}})
	require.NoError(t, err)
	require.NoError(t, valid.Publish(base))
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(paths.DropNew, valid.WriteID()+".json")))
	source := filepath.Join(paths.DropNew, "invalid")
	require.NoError(t, os.WriteFile(source, []byte("evidence"), 0o600))
	importer := NewAuthoredDropImporter(base, store)
	denied := errors.New("injected rename refusal")
	importer.rename = func(*os.Root, string, string) error { return denied }
	result, err := importer.Import(context.Background(), time.Now())
	require.ErrorIs(t, err, denied)
	require.Zero(t, result.Quarantined)
	require.Zero(t, result.Completed)
	data, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, "evidence", string(data))
	status, err := ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Equal(t, 1, status.Pending)
	require.Zero(t, status.Quarantined)
}

func TestAuthoredDropDistinctEqualWritesAndCrossBatchTieOrder(t *testing.T) {
	base, store := accountingFixture(t)
	at := time.Unix(8, 9).UTC()
	batch := AccountingBatch{Savings: []SavingsEvent{{TS: at, Tool: "same", Saved: 6}}, CLI: []CLIEvent{{TS: at, SessionID: "same", Verb: "same"}}}
	first, err := NewAccountingDrop(batch)
	require.NoError(t, err)
	second, err := NewAccountingDrop(batch)
	require.NoError(t, err)
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{second}}))
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first}}))
	rows, err := store.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	totals, _, _, err := store.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, SavingsTotalsRow{Saved: 12, Calls: 2}, totals[""])
	// Distinguishable content under IDs from the same pair verifies order
	// independently of the insertion sequence across transactions.
	other, err := OpenSidecar(filepath.Join(t.TempDir(), "other.sqlite"))
	require.NoError(t, err)
	defer other.Close()
	a, b := first.content, second.content
	a.CLI = []CLIEvent{{TS: at, SessionID: "s", Verb: "first"}}
	b.CLI = []CLIEvent{{TS: at, SessionID: "s", Verb: "second"}}
	aa, err := encodeAccountingDrop(a)
	require.NoError(t, err)
	bb, err := encodeAccountingDrop(b)
	require.NoError(t, err)
	require.NoError(t, other.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{bb}}))
	require.NoError(t, other.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{aa}}))
	cli, err := other.CLIEventsBySession("s")
	require.NoError(t, err)
	require.Equal(t, []CLIEvent{{TS: at, SessionID: "s", Verb: "first"}, {TS: at, SessionID: "s", Verb: "second"}}, cli)
	// A delayed conflict is quarantined while another valid file still imports.
	a.CLI[0].Verb = "conflict"
	conflicting, err := encodeAccountingDrop(a)
	require.NoError(t, err)
	require.NoError(t, conflicting.Publish(base))
	distinct, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "new"}}})
	require.NoError(t, err)
	require.NoError(t, distinct.Publish(base))
	result, err := NewAuthoredDropImporter(base, store).Import(context.Background(), time.Now())
	require.NoError(t, err)
	require.Equal(t, AccountingImportResult{Completed: 1, Quarantined: 1}, result)
}

func TestAuthoredDropPendingIsUncappedAndImportIsBounded(t *testing.T) {
	base, store := accountingFixture(t)
	const count = 2*accountingImportFiles + 3
	for n := range count {
		drop, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{TS: time.Unix(int64(n+1), 0).UTC(), Verb: "query"}}})
		require.NoError(t, err)
		require.NoError(t, drop.Publish(base))
	}
	status, err := ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Equal(t, count, status.Pending)
	importer := NewAuthoredDropImporter(base, store)
	out, err := importer.Import(context.Background(), time.Now())
	require.NoError(t, err)
	require.Equal(t, accountingImportFiles, out.Completed)
	status, err = ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Equal(t, count-accountingImportFiles, status.Pending)
	for range 2 {
		_, err := importer.Import(context.Background(), time.Now())
		require.NoError(t, err)
	}
	rows, err := store.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, rows, count)
}

func TestAuthoredDropCanonicalFilenameInvalidPayloadHasNoEffect(t *testing.T) {
	base, store := accountingFixture(t)
	valid, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{Tool: "read", Saved: 7}}})
	require.NoError(t, err)
	require.NoError(t, valid.Publish(base))
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(paths.DropNew, valid.WriteID()+".json"), valid.encoded[:len(valid.encoded)-1], 0o600))
	result, err := NewAuthoredDropImporter(base, store).Import(context.Background(), time.Now())
	require.NoError(t, err)
	require.Equal(t, AccountingImportResult{Quarantined: 1}, result)
	totals, _, _, err := store.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, totals)
	var marks int
	require.NoError(t, store.db.QueryRow(`SELECT COUNT(*) FROM accounting_drops`).Scan(&marks))
	require.Zero(t, marks)
}

func TestAuthoredDropNilStoreCannotAcknowledgeOrDelete(t *testing.T) {
	base := t.TempDir()
	drop, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "query"}}})
	require.NoError(t, err)
	require.NoError(t, drop.Publish(base))
	var store *SidecarStore
	result, err := NewAuthoredDropImporter(base, store).Import(context.Background(), time.Now())
	require.ErrorContains(t, err, "requires an authored store")
	require.Zero(t, result.Completed)
	status, err := ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Equal(t, 1, status.Pending)
	require.NoError(t, store.ApplyAccounting(AccountingBatch{}), "legacy empty/nil behavior changed")
}

func TestAuthoredDropBeforeRenameHasNoEffect(t *testing.T) {
	base, store := accountingFixture(t)
	drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{Tool: "read", Saved: 27}}})
	require.NoError(t, err)
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(paths.DropTmp, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(paths.DropTmp, "complete-but-unpublished"), drop.encoded, 0o600))
	out, err := NewAuthoredDropImporter(base, store).Import(context.Background(), time.Now())
	require.NoError(t, err)
	require.Zero(t, out.Completed)
	totals, _, _, err := store.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, totals)
	_, err = os.Stat(filepath.Join(paths.DropTmp, "complete-but-unpublished"))
	require.NoError(t, err)
}
