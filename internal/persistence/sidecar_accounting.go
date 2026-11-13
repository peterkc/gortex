package persistence

import (
	"database/sql"
	"fmt"
	"sort"
	"time"
)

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
