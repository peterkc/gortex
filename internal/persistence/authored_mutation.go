package persistence

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Build once under the same cross-process lock that reloads and publishes.
// Peer writers queue behind the SQLite-equivalent busy bound, not a finite
// number of optimistic retries. Public Write keeps replay idempotency.
func (s *AuthoredStore) mutateAuthored(build func([]AuthoredRecord) ([]AuthoredRecord, error)) error {
	return s.write(nil, authoredWriteOptions{build: func() ([]AuthoredRecord, error) {
		s.mu.Lock()
		records := authoredSortedRecords(s.records)
		s.mu.Unlock()
		return build(records)
	}})
}

func authoredPrior(records []AuthoredRecord, kind AuthoredKind, repo, id string) AuthoredRecord {
	for _, record := range records {
		if record.Kind == kind && record.RepoKey == repo && record.ID == id {
			return record
		}
	}
	return AuthoredRecord{Kind: kind, RepoKey: repo, ID: id}
}

func authoredUpdate(records []AuthoredRecord, kind AuthoredKind, repo, id string, value any) (AuthoredRecord, error) {
	prior := authoredPrior(records, kind, repo, id)
	record := AuthoredRecord{Kind: kind, RepoKey: repo, ID: id, Revision: prior.Revision + 1, Tombstone: value == nil}
	if value != nil {
		data, err := json.Marshal(value)
		if err != nil {
			return record, err
		}
		record.Data = data
	}
	return record, nil
}

func (s *AuthoredStore) putAuthored(kind AuthoredKind, repo, id string, value any) error {
	return s.mutateAuthored(func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		row, err := authoredUpdate(records, kind, repo, id, value)
		return []AuthoredRecord{row}, err
	})
}

func (s *AuthoredStore) deleteAuthored(kind AuthoredKind, repo, id string) error {
	return s.mutateAuthored(func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		prior := authoredPrior(records, kind, repo, id)
		if prior.Revision == 0 || prior.Tombstone {
			return nil, nil
		}
		row, err := authoredUpdate(records, kind, repo, id, nil)
		return []AuthoredRecord{row}, err
	})
}

func (s *AuthoredStore) loadAuthored(kind AuthoredKind, repo string) ([]AuthoredRecord, error) {
	_, records, err := s.Snapshot()
	if err != nil {
		return nil, err
	}
	var rows []AuthoredRecord
	for _, record := range records {
		if record.Kind == kind && record.RepoKey == repo && !record.Tombstone {
			rows = append(rows, record)
		}
	}
	return rows, nil
}

// Event allocation retains the old AUTOINCREMENT clock, including tombstones.
// Inspect imported identities too, so an incomplete clock cannot replace data.
func authoredNextEvent(records []AuthoredRecord, kind AuthoredKind) (int64, AuthoredRecord, error) {
	prior := authoredPrior(records, AuthoredSequences, "", string(kind))
	var sequence authoredSequence
	if prior.Revision > 0 && !prior.Tombstone {
		if err := decodeAuthoredJSON(prior.Data, &sequence); err != nil {
			return 0, AuthoredRecord{}, err
		}
	}
	for _, record := range records {
		if record.Kind == kind {
			id, err := strconv.ParseInt(record.ID, 10, 64)
			if err != nil {
				return 0, AuthoredRecord{}, err
			}
			sequence.Value = max(sequence.Value, id)
		}
	}
	if sequence.Value == math.MaxInt64 {
		return 0, AuthoredRecord{}, fmt.Errorf("authored %s sequence exhausted: %w", kind, ErrAuthoredInvalid)
	}
	sequence.Value++
	row, err := authoredUpdate(records, AuthoredSequences, "", string(kind), sequence)
	return sequence.Value, row, err
}
