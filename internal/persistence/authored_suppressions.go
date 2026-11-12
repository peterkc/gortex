package persistence

import (
	"sort"
	"time"
)

func (s *AuthoredStore) LoadSuppression(repoKey, id string) (SuppressionEntry, bool) {
	_, records, err := s.snapshotAuthored([]authoredRead{{AuthoredSuppressions, repoKey, []string{id}}})
	if err != nil {
		return SuppressionEntry{}, false
	}
	for _, record := range records {
		if record.ID == id && !record.Tombstone {
			var row authoredSuppressionEntry
			if err := decodeAuthoredJSON(record.Data, &row); err != nil {
				return SuppressionEntry{}, false
			}
			return SuppressionEntry(row), true
		}
	}
	return SuppressionEntry{}, false
}

func (s *AuthoredStore) LoadSuppressions(repoKey string) ([]SuppressionEntry, error) {
	records, err := s.loadAuthored(AuthoredSuppressions, repoKey)
	if err != nil {
		return nil, err
	}
	var rows []SuppressionEntry
	for _, record := range records {
		var row authoredSuppressionEntry
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		rows = append(rows, SuppressionEntry(row))
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := unixOrZero(rows[i].LastHit), unixOrZero(rows[j].LastHit)
		if a != b {
			return a > b
		}
		a, b = unixOrZero(rows[i].Created), unixOrZero(rows[j].Created)
		if a != b {
			return a > b
		}
		return rows[i].IdentityKey < rows[j].IdentityKey
	})
	return rows, nil
}

func (s *AuthoredStore) UpsertSuppression(repoKey string, row SuppressionEntry) error {
	row.Created, row.LastHit = fromUnix(unixOrZero(row.Created)), fromUnix(unixOrZero(row.LastHit))
	return s.putAuthored(AuthoredSuppressions, repoKey, row.IdentityKey, authoredSuppressionEntry(row))
}

func (s *AuthoredStore) DeleteSuppression(repoKey, id string) error {
	return s.deleteAuthored(AuthoredSuppressions, repoKey, id)
}

func (s *AuthoredStore) BumpSuppressionHit(repoKey, id string, at time.Time) error {
	return s.mutateAuthored([]authoredRead{{AuthoredSuppressions, repoKey, []string{id}}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		prior := authoredPrior(records, AuthoredSuppressions, repoKey, id)
		if prior.Revision == 0 || prior.Tombstone {
			return nil, nil
		}
		var row authoredSuppressionEntry
		if err := decodeAuthoredJSON(prior.Data, &row); err != nil {
			return nil, err
		}
		row.HitCount++
		row.LastHit = fromUnix(unixOrZero(at))
		update, err := authoredUpdate(records, AuthoredSuppressions, repoKey, id, row)
		return []AuthoredRecord{update}, err
	})
}
