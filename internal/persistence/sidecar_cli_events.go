package persistence

import (
	"fmt"
	"time"
)

// CLI-verb ledger. The cli_events table records one row per CLI verb that
// ran under a correlation session id. Unlike the opt-in savings ledger it
// carries no consent gate and no daily-aggregate dimension: it is a thin,
// consent-free, per-event log scoped by session_id so a context-budget
// receipt can name the exact verbs (and the safety steps derived from them)
// a single agent session drove through the CLI.
//
// Modeled on savings_events: one row per event, with time/session queries.
// ApplyAccounting can group these rows with savings in one transaction. The
// session_id lets a receipt read exactly one session's verbs.

// CLIEvent is one recorded CLI-verb invocation.
type CLIEvent struct {
	TS        time.Time
	SessionID string
	Verb      string
}

// AddCLIEvent books one CLI-verb invocation as a single INSERT. Durable at
// the call — a SIGKILLed process loses nothing. A zero ts is stamped with
// the current time.
func (s *SidecarStore) AddCLIEvent(ts time.Time, sessionID, verb string) error {
	return s.ApplyAccounting(AccountingBatch{CLI: []CLIEvent{{TS: ts, SessionID: sessionID, Verb: verb}}})
}

// CLIEventsSince returns events with ts >= since, oldest first.
// since=zero returns everything.
func (s *SidecarStore) CLIEventsSince(since time.Time) ([]CLIEvent, error) {
	if s == nil {
		return nil, nil
	}
	rows, err := s.db.Query(
		`SELECT e.ts, e.session_id, e.verb FROM cli_events e LEFT JOIN accounting_event_ids d ON d.kind = 'cli' AND d.event_id = e.id WHERE e.ts >= ? ORDER BY e.ts, COALESCE(d.write_id, ''), e.id`,
		unixOrZero(since),
	)
	if err != nil {
		return nil, fmt.Errorf("persistence: cli events since: %w", err)
	}
	defer rows.Close()

	var out []CLIEvent
	for rows.Next() {
		var ev CLIEvent
		var tsN int64
		if err := rows.Scan(&tsN, &ev.SessionID, &ev.Verb); err != nil {
			return nil, err
		}
		ev.TS = time.Unix(0, tsN).UTC()
		out = append(out, ev)
	}
	return out, rows.Err()
}

// CLIEventsBySession returns every event for one correlation session id,
// oldest first.
func (s *SidecarStore) CLIEventsBySession(sessionID string) ([]CLIEvent, error) {
	if s == nil {
		return nil, nil
	}
	rows, err := s.db.Query(
		`SELECT e.ts, e.session_id, e.verb FROM cli_events e LEFT JOIN accounting_event_ids d ON d.kind = 'cli' AND d.event_id = e.id WHERE e.session_id = ? ORDER BY e.ts, COALESCE(d.write_id, ''), e.id`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("persistence: cli events by session: %w", err)
	}
	defer rows.Close()

	var out []CLIEvent
	for rows.Next() {
		var ev CLIEvent
		var tsN int64
		if err := rows.Scan(&tsN, &ev.SessionID, &ev.Verb); err != nil {
			return nil, err
		}
		ev.TS = time.Unix(0, tsN).UTC()
		out = append(out, ev)
	}
	return out, rows.Err()
}
