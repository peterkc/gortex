package persistence

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredNativeDropGroupedSyncReplayResetAndOrdering(t *testing.T) {
	store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	commits := 0
	store.engine.fault = func(point string) error {
		if point == "before_commit" {
			commits++
		}
		return nil
	}
	at := time.Unix(1234, 987).UTC()
	makeDrop := func(label string) AccountingDrop {
		drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{TS: at, SessionID: label, Tool: "read", Repo: "r", Language: "go", Model: "m", Client: "c", Saved: 23, Returned: 7}}, CLI: []CLIEvent{{TS: at, SessionID: label, Verb: label}}})
		require.NoError(t, err)
		return drop
	}
	first, second := makeDrop("first"), makeDrop("second")
	require.Less(t, first.WriteID(), second.WriteID())
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{second, first, first}}))
	require.Equal(t, 1, commits)
	savings, err := store.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, savings, 2)
	require.Equal(t, []string{"first", "second"}, []string{savings[0].SessionID, savings[1].SessionID})
	require.Equal(t, first.content.Savings[0], savings[0])
	cli, err := store.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second"}, []string{cli[0].Verb, cli[1].Verb})
	require.Equal(t, first.content.CLI[0], cli[0])
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first, second}}))
	require.Equal(t, 1, commits)
	totals, earliest, latest, err := store.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, SavingsTotalsRow{Saved: 46, Returned: 14, Calls: 2}, totals[""])
	require.Equal(t, at, earliest)
	require.Equal(t, at, latest)
	require.NoError(t, store.ResetSavings())
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first}}))
	totals, _, _, err = store.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, totals)
	_, records, err := store.Snapshot()
	require.NoError(t, err)
	markers, ordering := 0, 0
	for _, row := range records {
		if row.Tombstone {
			continue
		}
		if row.Kind == AuthoredAccountingDrops {
			markers++
		}
		if row.Kind == AuthoredAccountingEventIDs && strings.HasPrefix(row.ID, "savings/") {
			ordering++
		}
	}
	require.Equal(t, 2, markers)
	require.Zero(t, ordering)
	require.NoError(t, store.Close())
	store = openAuthoredTestStore(t, store.dir)
	require.NoError(t, store.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first, second}}))
	totals, _, _, err = store.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, totals)
	cli, err = store.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, cli, 2)
	// The same UUID tie order holds when separate commits arrive backwards.
	other := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, other.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{second}}))
	require.NoError(t, other.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first}}))
	cli, err = other.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, []CLIEvent{first.content.CLI[0], second.content.CLI[0]}, cli)
}

func TestAuthoredNativeDropConflictAndLostReplyAreAtomic(t *testing.T) {
	base := t.TempDir()
	owner := NewAuthoredService(base)
	records := owner.Sidecar(DefaultSidecarPath(base))
	defer func() { require.NoError(t, owner.Close()) }()
	first, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "old"}}})
	require.NoError(t, err)
	require.NoError(t, records.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{first}}))
	content := first.content
	content.CLI = []CLIEvent{{TS: first.content.CLI[0].TS, Verb: "conflict"}}
	conflict, err := encodeAccountingDrop(content)
	require.NoError(t, err)
	distinct, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "new"}}})
	require.NoError(t, err)
	err = records.ApplyAccounting(AccountingBatch{Drops: []AccountingDrop{distinct, conflict}})
	var cause *AccountingDropConflictError
	require.ErrorAs(t, err, &cause)
	require.Equal(t, first.WriteID(), cause.WriteID)
	rows, err := records.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "old", rows[0].Verb)
	drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{Tool: "read", Saved: 31}}})
	require.NoError(t, err)
	require.NoError(t, drop.Publish(base))
	calls := 0
	owner.store.engine.fault = func(point string) error {
		if point == "after_commit" {
			calls++
			return errors.New("lost commit reply")
		}
		return nil
	}
	importer := NewAuthoredDropImporter(base, records)
	result, err := importer.Import(context.Background(), time.Now())
	require.ErrorIs(t, err, ErrAccountingCommitUncertain)
	require.Zero(t, result.Completed)
	_, err = importer.Import(context.Background(), time.Now())
	require.ErrorIs(t, err, ErrAccountingCommitUncertain)
	require.Equal(t, 1, calls)
	status, err := ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Equal(t, 1, status.Pending)
	require.NoError(t, owner.Close())
	owner = NewAuthoredService(base)
	records = owner.Sidecar(DefaultSidecarPath(base))
	result, err = NewAuthoredDropImporter(base, records).Import(context.Background(), time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, result.Completed)
	totals, _, _, err := records.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, SavingsTotalsRow{Saved: 31, Calls: 1}, totals[""])
	status, err = ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Zero(t, status.Pending)
}
