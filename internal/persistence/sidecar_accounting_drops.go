package persistence

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

var ErrAccountingCommitUncertain = errors.New("persistence: accounting commit outcome is uncertain; reopen to reconcile")

type AccountingDropConflictError struct{ WriteID string }

func (e *AccountingDropConflictError) Error() string {
	return fmt.Sprintf("%s: %s", ErrAccountingDropConflict, e.WriteID)
}
func (e *AccountingDropConflictError) Unwrap() error { return ErrAccountingDropConflict }

type accountingOrder struct{ savings, cli []string }

func mergeAccountingDrops(tx *sql.Tx, batch AccountingBatch) (AccountingBatch, accountingOrder, error) {
	batch.Savings = slices.Clone(batch.Savings)
	batch.CLI = slices.Clone(batch.CLI)
	order := accountingOrder{savings: make([]string, len(batch.Savings)), cli: make([]string, len(batch.CLI))}
	for _, drop := range batch.Drops {
		if len(drop.encoded) == 0 {
			return AccountingBatch{}, order, errors.New("persistence: unprepared accounting import")
		}
		var previous string
		err := tx.QueryRow(`SELECT checksum FROM accounting_drops WHERE write_id = ?`, drop.WriteID()).Scan(&previous)
		switch {
		case err == nil:
			if previous != drop.checksum {
				return AccountingBatch{}, order, &AccountingDropConflictError{WriteID: drop.WriteID()}
			}
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return AccountingBatch{}, order, fmt.Errorf("persistence: accounting replay check: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO accounting_drops (write_id, checksum) VALUES (?,?)`, drop.WriteID(), drop.checksum); err != nil {
			return AccountingBatch{}, order, fmt.Errorf("persistence: accounting replay marker: %w", err)
		}
		for _, event := range drop.content.Savings {
			batch.Savings = append(batch.Savings, event)
			order.savings = append(order.savings, drop.WriteID())
		}
		for _, event := range drop.content.CLI {
			batch.CLI = append(batch.CLI, event)
			order.cli = append(order.cli, drop.WriteID())
		}
	}
	return batch, order, nil
}

func recordAccountingOrder(tx *sql.Tx, kind string, result sql.Result, writeID string) error {
	if writeID == "" {
		return nil
	}
	id, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("persistence: accounting event ID: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO accounting_event_ids (kind, event_id, write_id) VALUES (?,?,?)`, kind, id, writeID); err != nil {
		return fmt.Errorf("persistence: accounting event order: %w", err)
	}
	return nil
}
