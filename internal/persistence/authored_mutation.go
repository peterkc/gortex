package persistence

import (
	"encoding/json"
	"fmt"
	"math"
)

// Build once under the same owner exclusion that checks guards and commits.
// Public Write keeps replay idempotency.
func (s *AuthoredStore) mutateAuthored(reads []authoredRead, build func([]AuthoredRecord) ([]AuthoredRecord, error)) error {
	return s.write(nil, authoredWriteOptions{build: func() ([]AuthoredRecord, error) {
		records, err := s.selectedRecords(s.engine.db, reads)
		if err != nil {
			return nil, err
		}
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
	return s.mutateAuthored([]authoredRead{{kind, repo, []string{id}}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		row, err := authoredUpdate(records, kind, repo, id, value)
		return []AuthoredRecord{row}, err
	})
}

func (s *AuthoredStore) deleteAuthored(kind AuthoredKind, repo, id string) error {
	return s.mutateAuthored([]authoredRead{{kind, repo, []string{id}}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		prior := authoredPrior(records, kind, repo, id)
		if prior.Revision == 0 || prior.Tombstone {
			return nil, nil
		}
		row, err := authoredUpdate(records, kind, repo, id, nil)
		return []AuthoredRecord{row}, err
	})
}

func (s *AuthoredStore) loadAuthored(kind AuthoredKind, repo string) ([]AuthoredRecord, error) {
	_, records, err := s.snapshotAuthored([]authoredRead{{kind: kind, repo: repo}})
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
func (s *AuthoredStore) nextAuthoredEvent(records []AuthoredRecord, kind AuthoredKind) (int64, AuthoredRecord, error) {
	prior := authoredPrior(records, AuthoredSequences, "", string(kind))
	var sequence authoredSequence
	if prior.Revision > 0 && !prior.Tombstone {
		if err := decodeAuthoredJSON(prior.Data, &sequence); err != nil {
			return 0, AuthoredRecord{}, err
		}
	}
	maximum, err := s.eventMaximum(kind)
	if err != nil {
		return 0, AuthoredRecord{}, err
	}
	sequence.Value = max(sequence.Value, maximum)
	if sequence.Value == math.MaxInt64 {
		return 0, AuthoredRecord{}, fmt.Errorf("authored %s sequence exhausted: %w", kind, ErrAuthoredInvalid)
	}
	sequence.Value++
	row, err := authoredUpdate(records, AuthoredSequences, "", string(kind), sequence)
	return sequence.Value, row, err
}
