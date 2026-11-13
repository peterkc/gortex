package persistence

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// ApplyAccounting is the one daemon/import path. Replay guards, lifetime marks,
// event order, records, totals and both allocation clocks share one synced batch.
func (s *AuthoredStore) ApplyAccounting(batch AccountingBatch) error {
	if s == nil {
		if len(batch.Drops) != 0 {
			return errors.New("persistence: accounting import requires an authored store")
		}
		return nil
	}
	if len(batch.Savings)+len(batch.CLI)+len(batch.Drops) == 0 {
		return nil
	}
	candidates := append([]SavingsEvent(nil), batch.Savings...)
	ids := make([]string, 0, len(batch.Drops))
	for _, drop := range batch.Drops {
		if len(drop.encoded) == 0 {
			return errors.New("persistence: unprepared accounting import")
		}
		ids = append(ids, drop.WriteID())
		candidates = append(candidates, drop.content.Savings...)
	}
	var reads []authoredRead
	if len(candidates) != 0 {
		_, buckets, _ := prepareAuthoredSavings(candidates)
		reads = authoredSavingsReads(buckets)
	}
	reads = append(reads, authoredRead{AuthoredAccountingDrops, "", ids})
	hasCLI := len(batch.CLI) != 0
	for _, drop := range batch.Drops {
		hasCLI = hasCLI || len(drop.content.CLI) != 0
	}
	if hasCLI {
		reads = append(reads, authoredRead{AuthoredSequences, "", []string{string(AuthoredCLIEvents)}})
	}
	err := s.mutateAuthored(reads, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		savings := append([]SavingsEvent(nil), batch.Savings...)
		cli := append([]CLIEvent(nil), batch.CLI...)
		order := accountingOrder{savings: make([]string, len(savings)), cli: make([]string, len(cli))}
		var updates []AuthoredRecord
		seen := map[string]string{}
		for _, drop := range batch.Drops {
			previous, ok := seen[drop.WriteID()]
			if !ok {
				prior := authoredPrior(records, AuthoredAccountingDrops, "", drop.WriteID())
				if prior.Revision != 0 {
					if prior.Tombstone {
						return nil, fmt.Errorf("authored accounting marker is tombstoned: %w", ErrAuthoredInvalid)
					}
					var marker authoredAccountingDrop
					if err := decodeAuthoredJSON(prior.Data, &marker); err != nil {
						return nil, err
					}
					previous, ok = marker.Checksum, true
				}
			}
			if ok {
				if previous != drop.checksum {
					return nil, &AccountingDropConflictError{WriteID: drop.WriteID()}
				}
				continue
			}
			seen[drop.WriteID()] = drop.checksum
			marker, err := authoredUpdate(records, AuthoredAccountingDrops, "", drop.WriteID(), authoredAccountingDrop{Checksum: drop.checksum})
			if err != nil {
				return nil, err
			}
			updates = append(updates, marker)
			for _, event := range drop.content.Savings {
				savings = append(savings, event)
				order.savings = append(order.savings, drop.WriteID())
			}
			for _, event := range drop.content.CLI {
				cli = append(cli, event)
				order.cli = append(order.cli, drop.WriteID())
			}
		}
		events, buckets, meta := prepareAuthoredSavings(savings)
		if len(events) != 0 {
			rows, err := s.authoredSavingsUpdates(records, events, buckets, meta)
			if err != nil {
				return nil, err
			}
			updates = append(updates, rows...)
			id, _, err := s.nextAuthoredEvent(records, AuthoredSavingsEvents)
			if err != nil {
				return nil, err
			}
			for n, writeID := range order.savings {
				if writeID == "" {
					continue
				}
				row, err := authoredUpdate(records, AuthoredAccountingEventIDs, "", "savings/"+strconv.FormatInt(id+int64(n), 10), authoredAccountingEventID{WriteID: writeID})
				if err != nil {
					return nil, err
				}
				updates = append(updates, row)
			}
		}
		if len(cli) != 0 {
			id, _, err := s.nextAuthoredEvent(records, AuthoredCLIEvents)
			if err != nil {
				return nil, err
			}
			if int64(len(cli)-1) > math.MaxInt64-id {
				return nil, fmt.Errorf("authored cli_events sequence exhausted: %w", ErrAuthoredInvalid)
			}
			for n, event := range cli {
				if event.TS.IsZero() {
					event.TS = time.Now()
				}
				event.TS = time.Unix(0, event.TS.UTC().UnixNano()).UTC()
				key := strconv.FormatInt(id+int64(n), 10)
				row, err := authoredUpdate(records, AuthoredCLIEvents, "", key, authoredCLIEvent(event))
				if err != nil {
					return nil, err
				}
				updates = append(updates, row)
				if order.cli[n] != "" {
					row, err = authoredUpdate(records, AuthoredAccountingEventIDs, "", "cli/"+key, authoredAccountingEventID{WriteID: order.cli[n]})
					if err != nil {
						return nil, err
					}
					updates = append(updates, row)
				}
			}
			sequence, err := authoredUpdate(records, AuthoredSequences, "", string(AuthoredCLIEvents), authoredSequence{Value: id + int64(len(cli)-1)})
			if err != nil {
				return nil, err
			}
			updates = append(updates, sequence)
		}
		return updates, nil
	})
	if errors.Is(err, ErrAuthoredIndeterminate) {
		return fmt.Errorf("%w: %w", ErrAccountingCommitUncertain, err)
	}
	return err
}

func prepareAuthoredSavings(events []SavingsEvent) ([]SavingsEvent, map[string]SavingsTotalsRow, map[string]int64) {
	rows := make([]SavingsEvent, len(events))
	buckets := map[string]SavingsTotalsRow{}
	var first, last int64
	for n, event := range events {
		if event.TS.IsZero() {
			event.TS = time.Now()
		}
		ts := event.TS.UTC().UnixNano()
		event.TS = time.Unix(0, ts).UTC()
		rows[n] = event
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
	return rows, buckets, map[string]int64{"first_seen": first, "last_updated": last}
}

func authoredEventOrders(records []AuthoredRecord, kind string) (map[string]string, error) {
	out := map[string]string{}
	for _, record := range records {
		if record.Kind != AuthoredAccountingEventIDs || record.Tombstone || !strings.HasPrefix(record.ID, kind+"/") {
			continue
		}
		var row authoredAccountingEventID
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		out[strings.TrimPrefix(record.ID, kind+"/")] = row.WriteID
	}
	return out, nil
}
