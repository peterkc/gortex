package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
)

var ErrAuthoredRetryLimit = errors.New("authored mutation retry limit reached")

const authoredMutationAttempts = 8

// A consumer's read/modify/write must reject even identical stale updates.
// Public Write retains identical-rewrite idempotency for migration/replay.
func (s *AuthoredStore) mutateAuthored(build func([]AuthoredRecord) ([]AuthoredRecord, error)) error {
	for range authoredMutationAttempts {
		_, records, err := s.Snapshot()
		if err != nil {
			return err
		}
		updates, err := build(records)
		if err != nil {
			return err
		}
		err = s.write(updates, authoredWriteOptions{})
		if !errors.Is(err, ErrAuthoredConflict) {
			return err
		}
	}
	return fmt.Errorf("%w after %d conflicts: %w", ErrAuthoredRetryLimit, authoredMutationAttempts, ErrAuthoredConflict)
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
