package persistence

import (
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// AccountingBatch carries the two existing event kinds through one apply path.
// The drop step will add replay markers to this same transaction, not another
// accounting implementation.
type AccountingBatch struct {
	Savings []SavingsEvent
	CLI     []CLIEvent
	Drops   []AccountingDrop
}

// ApplyAccounting commits records and savings totals together. An empty batch
// does no work; a failed batch has no partial effect.
func (s *SidecarStore) ApplyAccounting(batch AccountingBatch) error {
	if s == nil || len(batch.Savings)+len(batch.CLI) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	op := "persistence: savings tx"
	if len(batch.Savings) == 0 {
		op = "persistence: cli event"
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer func() { _ = tx.Rollback() }()
	if len(batch.Savings) != 0 {
		if err := addSavingsObservations(tx, batch.Savings); err != nil {
			return err
		}
	}
	for _, event := range batch.CLI {
		ts := event.TS
		if ts.IsZero() {
			ts = time.Now()
		}
		if _, err := tx.Exec(`INSERT INTO cli_events (ts, session_id, verb) VALUES (?,?,?)`, ts.UTC().UnixNano(), event.SessionID, event.Verb); err != nil {
			return fmt.Errorf("persistence: cli event: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		if len(batch.Savings) == 0 {
			return fmt.Errorf("%s: %w", op, err)
		}
		return err
	}
	if len(batch.Savings) != 0 {
		s.noteSavingsCommit()
	}
	return nil
}

func addSavingsObservations(tx *sql.Tx, evs []SavingsEvent) error {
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
	for _, ev := range evs {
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

		if _, err := insert.Exec(
			tsN, ev.SessionID, ev.Tool, ev.Repo, ev.Language, ev.Model, ev.Client, ev.Returned, ev.Saved,
		); err != nil {
			return fmt.Errorf("persistence: savings event: %w", err)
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
