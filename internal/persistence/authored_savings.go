package persistence

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"
)

func (s *AuthoredStore) AddSavingsObservation(event SavingsEvent) error {
	return s.AddSavingsObservations([]SavingsEvent{event})
}

func (s *AuthoredStore) AddSavingsObservations(events []SavingsEvent) error {
	if s == nil || len(events) == 0 {
		return nil
	}
	rows := make([]SavingsEvent, len(events))
	buckets := map[string]SavingsTotalsRow{}
	var first, last int64
	for i, event := range events {
		if event.TS.IsZero() {
			event.TS = time.Now()
		}
		ts := event.TS.UTC().UnixNano()
		event.TS = time.Unix(0, ts).UTC()
		rows[i] = event
		if first == 0 || ts < first {
			first = ts
		}
		last = max(last, ts)
		keys := []string{""}
		if event.Repo != "" {
			keys = append(keys, "repo:"+event.Repo)
		}
		if event.Language != "" {
			keys = append(keys, "lang:"+event.Language)
		}
		for _, key := range keys {
			row := buckets[key]
			row.Saved += event.Saved
			row.Returned += event.Returned
			row.Calls++
			buckets[key] = row
		}
	}
	err := s.mutateAuthored(authoredSavingsReads(buckets), func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		return s.authoredSavingsUpdates(records, rows, buckets, map[string]int64{"first_seen": first, "last_updated": last})
	})

	return err
}

func authoredSavingsReads(buckets map[string]SavingsTotalsRow) []authoredRead {
	ids := make([]string, 0, len(buckets))
	for bucket := range buckets {
		ids = append(ids, bucket)
	}
	return []authoredRead{
		{AuthoredSavingsTotals, "", ids},
		{AuthoredSavingsMeta, "", []string{"first_seen", "last_updated"}},
		{AuthoredSequences, "", []string{string(AuthoredSavingsEvents)}},
	}
}

func (s *AuthoredStore) authoredSavingsUpdates(records []AuthoredRecord, events []SavingsEvent, buckets map[string]SavingsTotalsRow, meta map[string]int64) ([]AuthoredRecord, error) {
	var updates []AuthoredRecord
	if len(events) > 0 {
		id, _, err := s.nextAuthoredEvent(records, AuthoredSavingsEvents)
		if err != nil {
			return nil, err
		}
		if int64(len(events)-1) > math.MaxInt64-id {
			return nil, fmt.Errorf("authored savings_events sequence exhausted: %w", ErrAuthoredInvalid)
		}
		for i, event := range events {
			data, err := json.Marshal(authoredSavingsEvent(event))
			if err != nil {
				return nil, err
			}
			updates = append(updates, AuthoredRecord{Kind: AuthoredSavingsEvents, ID: strconv.FormatInt(id+int64(i), 10), Revision: 1, Data: data})
		}
		sequence, err := authoredUpdate(records, AuthoredSequences, "", "savings_events", authoredSequence{Value: id + int64(len(events)-1)})
		if err != nil {
			return nil, err
		}
		updates = append(updates, sequence)
	}
	for bucket, delta := range buckets {
		prior := authoredPrior(records, AuthoredSavingsTotals, "", bucket)
		var row authoredSavingsTotalsRow
		if prior.Revision > 0 && !prior.Tombstone {
			if err := decodeAuthoredJSON(prior.Data, &row); err != nil {
				return nil, err
			}
		}
		row.Saved += delta.Saved
		row.Returned += delta.Returned
		row.Calls += delta.Calls
		update, err := authoredUpdate(records, AuthoredSavingsTotals, "", bucket, row)
		if err != nil {
			return nil, err
		}
		updates = append(updates, update)
	}
	for key, value := range meta {
		prior := authoredPrior(records, AuthoredSavingsMeta, "", key)
		if prior.Revision > 0 && !prior.Tombstone {
			var row authoredSavingsMeta
			if err := decodeAuthoredJSON(prior.Data, &row); err != nil {
				return nil, err
			}
			if key == "first_seen" {
				value = min(value, row.Value)
			} else {
				value = max(value, row.Value)
			}
		}
		update, err := authoredUpdate(records, AuthoredSavingsMeta, "", key, authoredSavingsMeta{Value: value})
		if err != nil {
			return nil, err
		}
		updates = append(updates, update)
	}
	return updates, nil
}

func (s *AuthoredStore) SavingsTotals() (map[string]SavingsTotalsRow, time.Time, time.Time, error) {
	out := map[string]SavingsTotalsRow{}
	if s == nil {
		return out, time.Time{}, time.Time{}, nil
	}
	_, records, err := s.snapshotAuthored([]authoredRead{{kind: AuthoredSavingsTotals}, {kind: AuthoredSavingsMeta}})
	if err != nil {
		return nil, time.Time{}, time.Time{}, err
	}
	var first, last time.Time
	for _, record := range records {
		if record.Tombstone {
			continue
		}
		switch record.Kind {
		case AuthoredSavingsTotals:
			var row authoredSavingsTotalsRow
			if err := decodeAuthoredJSON(record.Data, &row); err != nil {
				return nil, time.Time{}, time.Time{}, err
			}
			out[record.ID] = SavingsTotalsRow(row)
		case AuthoredSavingsMeta:
			var row authoredSavingsMeta
			if err := decodeAuthoredJSON(record.Data, &row); err != nil {
				return nil, time.Time{}, time.Time{}, err
			}
			if record.ID == "first_seen" {
				first = fromUnix(row.Value)
			}
			if record.ID == "last_updated" {
				last = fromUnix(row.Value)
			}
		}
	}
	return out, first, last, nil
}

func (s *AuthoredStore) SavingsEventsSince(since time.Time) ([]SavingsEvent, error) {
	if s == nil {
		return nil, nil
	}
	records, err := s.loadAuthored(AuthoredSavingsEvents, "")
	if err != nil {
		return nil, err
	}
	type eventRow struct {
		event SavingsEvent
		id    int64
	}
	var rows []eventRow
	for _, record := range records {
		var row authoredSavingsEvent
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		if row.TS.UnixNano() < unixOrZero(since) {
			continue
		}
		id, err := strconv.ParseInt(record.ID, 10, 64)
		if err != nil {
			return nil, err
		}
		rows = append(rows, eventRow{SavingsEvent(row), id})
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i].event.TS.UnixNano(), rows[j].event.TS.UnixNano()
		if a != b {
			return a < b
		}
		return rows[i].id < rows[j].id
	})
	var out []SavingsEvent
	for _, row := range rows {
		out = append(out, row.event)
	}
	return out, nil
}

func (s *AuthoredStore) SavingsLegacyImportDone() bool {
	if s == nil {
		return true
	}
	_, records, err := s.snapshotAuthored([]authoredRead{{AuthoredMigrationMarks, "", []string{savingsLegacyMigrationKind}}})
	if err != nil {
		return false
	}
	for _, record := range records {
		if record.ID == savingsLegacyMigrationKind && !record.Tombstone {
			return true
		}
	}
	return false
}

// ImportLegacySavings is explicit only; opening this store never invokes it.
func (s *AuthoredStore) ImportLegacySavings(buckets map[string]SavingsTotalsRow, first, last time.Time, events []SavingsEvent) error {
	if s == nil {
		return nil
	}
	rows := make([]SavingsEvent, len(events))
	for i, event := range events {
		event.TS = time.Unix(0, unixOrZero(event.TS)).UTC()
		rows[i] = event
	}
	meta := map[string]int64{}
	if !first.IsZero() {
		meta["first_seen"] = unixOrZero(first)
	}
	if !last.IsZero() {
		meta["last_updated"] = unixOrZero(last)
	}
	reads := append(authoredSavingsReads(buckets), authoredRead{AuthoredMigrationMarks, "", []string{savingsLegacyMigrationKind}})
	return s.mutateAuthored(reads, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		mark := authoredPrior(records, AuthoredMigrationMarks, "", savingsLegacyMigrationKind)
		if mark.Revision > 0 && !mark.Tombstone {
			return nil, nil
		}
		updates, err := s.authoredSavingsUpdates(records, rows, buckets, meta)
		if err != nil {
			return nil, err
		}
		mark, err = authoredUpdate(records, AuthoredMigrationMarks, "", savingsLegacyMigrationKind, AuthoredMigrationMark{DoneAt: time.Now().UTC().UnixNano()})
		return append(updates, mark), err
	})
}

func (s *AuthoredStore) SavingsToolTotals(since time.Time) ([]SavingsToolRow, error) {
	events, err := s.SavingsEventsSince(since)
	if err != nil {
		return nil, err
	}
	byTool := map[string]SavingsToolRow{}
	for _, event := range events {
		row := byTool[event.Tool]
		row.Tool = event.Tool
		row.Saved += event.Saved
		row.Returned += event.Returned
		row.Calls++
		byTool[event.Tool] = row
	}
	var rows []SavingsToolRow
	for _, row := range byTool {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Saved != rows[j].Saved {
			return rows[i].Saved > rows[j].Saved
		}
		return rows[i].Tool < rows[j].Tool
	})
	return rows, nil
}

func (s *AuthoredStore) SavingsModelTotals(since time.Time) ([]SavingsDimRow, error) {
	return s.savingsDimensions(since, func(event SavingsEvent) string { return event.Model })
}
func (s *AuthoredStore) SavingsClientTotals(since time.Time) ([]SavingsDimRow, error) {
	return s.savingsDimensions(since, func(event SavingsEvent) string { return event.Client })
}
func (s *AuthoredStore) savingsDimensions(since time.Time, dimension func(SavingsEvent) string) ([]SavingsDimRow, error) {
	events, err := s.SavingsEventsSince(since)
	if err != nil {
		return nil, err
	}
	byName := map[string]SavingsDimRow{}
	for _, event := range events {
		name := dimension(event)
		if name == "" {
			continue
		}
		row := byName[name]
		row.Name = name
		row.Saved += event.Saved
		row.Returned += event.Returned
		row.Calls++
		byName[name] = row
	}
	var rows []SavingsDimRow
	for _, row := range byName {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Saved != rows[j].Saved {
			return rows[i].Saved > rows[j].Saved
		}
		return rows[i].Name < rows[j].Name
	})
	return rows, nil
}

func (s *AuthoredStore) ResetSavings() error {
	if s == nil {
		return nil
	}
	return s.mutateAuthored([]authoredRead{{kind: AuthoredSavingsEvents}, {kind: AuthoredSavingsTotals}, {kind: AuthoredSavingsMeta}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		var updates []AuthoredRecord
		for _, record := range records {
			if record.Tombstone {
				continue
			}
			if record.Kind == AuthoredSavingsEvents || record.Kind == AuthoredSavingsTotals || record.Kind == AuthoredSavingsMeta {
				record.Revision++
				record.Tombstone = true
				record.Data = nil
				updates = append(updates, record)
			}
		}
		return updates, nil
	})
}
