package persistence

import (
	"sort"
	"strconv"
	"time"
)

func (s *AuthoredStore) AddCLIEvent(ts time.Time, sessionID, verb string) error {
	return s.ApplyAccounting(AccountingBatch{CLI: []CLIEvent{{TS: ts, SessionID: sessionID, Verb: verb}}})
}

type authoredCLIEventRow struct {
	event CLIEvent
	id    int64
}

func (s *AuthoredStore) cliEventRows() ([]authoredCLIEventRow, error) {
	_, records, err := s.snapshotAuthored([]authoredRead{{kind: AuthoredCLIEvents}, {kind: AuthoredAccountingEventIDs}})
	if err != nil {
		return nil, err
	}
	orders, err := authoredEventOrders(records, "cli")
	if err != nil {
		return nil, err
	}
	var rows []authoredCLIEventRow
	for _, record := range records {
		if record.Kind != AuthoredCLIEvents || record.Tombstone {
			continue
		}
		var row authoredCLIEvent
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		id, err := strconv.ParseInt(record.ID, 10, 64)
		if err != nil {
			return nil, err
		}
		rows = append(rows, authoredCLIEventRow{CLIEvent(row), id})
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i].event.TS.UnixNano(), rows[j].event.TS.UnixNano()
		if a != b {
			return a < b
		}
		if a, b := orders[strconv.FormatInt(rows[i].id, 10)], orders[strconv.FormatInt(rows[j].id, 10)]; a != b {
			return a < b
		}
		return rows[i].id < rows[j].id
	})
	return rows, nil
}

func (s *AuthoredStore) CLIEventsSince(since time.Time) ([]CLIEvent, error) {
	if s == nil {
		return nil, nil
	}
	rows, err := s.cliEventRows()
	if err != nil {
		return nil, err
	}
	var out []CLIEvent
	for _, row := range rows {
		if row.event.TS.UnixNano() >= unixOrZero(since) {
			out = append(out, row.event)
		}
	}
	return out, nil
}

func (s *AuthoredStore) CLIEventsBySession(session string) ([]CLIEvent, error) {
	if s == nil {
		return nil, nil
	}
	rows, err := s.cliEventRows()
	if err != nil {
		return nil, err
	}
	var out []CLIEvent
	for _, row := range rows {
		if row.event.SessionID == session {
			out = append(out, row.event)
		}
	}
	return out, nil
}
