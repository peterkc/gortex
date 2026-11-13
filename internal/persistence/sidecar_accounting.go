package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"
)

// AccountingBatch carries the two existing event kinds through one apply path.
// Imported drops carry replay markers through this same transaction.
type AccountingBatch struct {
	Savings []SavingsEvent
	CLI     []CLIEvent
	Drops   []AccountingDrop
}

// ApplyAccounting commits records and savings totals together. An empty batch
// does no work; a failed batch has no partial effect.
func (s *SidecarStore) ApplyAccounting(batch AccountingBatch) (err error) {
	if s == nil {
		if len(batch.Drops) != 0 {
			return errors.New("persistence: accounting import requires an authored store")
		}
		return nil
	}
	if len(batch.Savings)+len(batch.CLI)+len(batch.Drops) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	op := "persistence: savings tx"
	if len(batch.Savings) == 0 && len(batch.Drops) == 0 {
		op = "persistence: cli event"
	}
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer conn.Close()
	if len(batch.Drops) != 0 {
		// PRAGMA synchronous is connection-local. Reserve this physical
		// connection until FULL commit and restoration are both complete.
		var previous int
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&previous); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
			return err
		}
		defer func() {
			if _, restoreErr := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA synchronous=%d", previous)); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("%w: restore accounting sync mode: %w", ErrAccountingCommitUncertain, restoreErr))
			}
		}()
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer func() { _ = tx.Rollback() }()
	var order accountingOrder
	if len(batch.Drops) != 0 {
		batch, order, err = mergeAccountingDrops(tx, batch)
		if err != nil {
			return err
		}
	}
	if len(batch.Savings) != 0 {
		if err := addSavingsObservations(tx, batch.Savings, order.savings); err != nil {
			return err
		}
	}
	for n, event := range batch.CLI {
		ts := event.TS
		if ts.IsZero() {
			ts = time.Now()
		}
		result, err := tx.Exec(`INSERT INTO cli_events (ts, session_id, verb) VALUES (?,?,?)`, ts.UTC().UnixNano(), event.SessionID, event.Verb)
		if err != nil {
			return fmt.Errorf("persistence: cli event: %w", err)
		}
		if order.cli != nil {
			if err := recordAccountingOrder(tx, "cli", result, order.cli[n]); err != nil {
				return err
			}
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		if len(batch.Drops) != 0 {
			return fmt.Errorf("%w: %w", ErrAccountingCommitUncertain, commitErr)
		}
		if len(batch.Savings) == 0 {
			return fmt.Errorf("%s: %w", op, commitErr)
		}
		return commitErr
	}
	if len(batch.Savings) != 0 {
		s.noteSavingsCommit()
	}
	return nil
}

func addSavingsObservations(tx *sql.Tx, evs []SavingsEvent, writeIDs []string) error {
	insert, err := tx.Prepare(
		`INSERT INTO savings_events (ts, session_id, tool, repo, language, model, client, returned, saved) VALUES (?,?,?,?,?,?,?,?,?)`,
	)
	if err != nil {
		return fmt.Errorf("persistence: savings event: %w", err)
	}
	defer func() { _ = insert.Close() }()

	totals := make(map[string]*SavingsTotalsRow, 3)
	bump := func(bucket string, saved, returned int64) {
		r := totals[bucket]
		if r == nil {
			r = &SavingsTotalsRow{}
			totals[bucket] = r
		}
		r.Saved += saved
		r.Returned += returned
		r.Calls++
	}

	var minTS, maxTS int64
	for n, ev := range evs {
		ts := ev.TS
		if ts.IsZero() {
			ts = time.Now()
		}
		tsN := ts.UTC().UnixNano()
		if minTS == 0 || tsN < minTS {
			minTS = tsN
		}
		if tsN > maxTS {
			maxTS = tsN
		}

		result, err := insert.Exec(
			tsN, ev.SessionID, ev.Tool, ev.Repo, ev.Language, ev.Model, ev.Client, ev.Returned, ev.Saved,
		)
		if err != nil {
			return fmt.Errorf("persistence: savings event: %w", err)
		}
		if writeIDs != nil {
			if err := recordAccountingOrder(tx, "savings", result, writeIDs[n]); err != nil {
				return err
			}
		}

		bump("", ev.Saved, ev.Returned)
		if ev.Repo != "" {
			bump("repo:"+ev.Repo, ev.Saved, ev.Returned)
		}
		if ev.Language != "" {
			bump("lang:"+ev.Language, ev.Saved, ev.Returned)
		}
	}

	buckets := make([]string, 0, len(totals))
	for bucket := range totals {
		buckets = append(buckets, bucket)
	}
	sort.Strings(buckets)
	for _, bucket := range buckets {
		r := totals[bucket]
		if err := upsertSavingsBucket(tx, bucket, r.Saved, r.Returned, r.Calls); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(
		`INSERT INTO savings_meta (key, value) VALUES ('first_seen', ?)
		 ON CONFLICT(key) DO UPDATE SET value = MIN(savings_meta.value, excluded.value)`, minTS,
	); err != nil {
		return fmt.Errorf("persistence: savings meta: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO savings_meta (key, value) VALUES ('last_updated', ?)
		 ON CONFLICT(key) DO UPDATE SET value = MAX(savings_meta.value, excluded.value)`, maxTS,
	); err != nil {
		return fmt.Errorf("persistence: savings meta: %w", err)
	}

	return nil
}
