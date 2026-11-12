package persistence

import "sort"

func (s *AuthoredStore) LoadMemoriesRows(repoKey string) ([]MemoryEntry, error) {
	records, err := s.loadAuthored(AuthoredMemories, repoKey)
	if err != nil {
		return nil, err
	}
	var rows []MemoryEntry
	for _, record := range records {
		var row authoredMemoryEntry
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		rows = append(rows, MemoryEntry(row))
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := unixOrZero(rows[i].Timestamp), unixOrZero(rows[j].Timestamp)
		if a != b {
			return a < b
		}
		return rows[i].ID < rows[j].ID
	})
	return rows, nil
}

func (s *AuthoredStore) UpsertMemory(repoKey string, e MemoryEntry) error {
	e.Timestamp, e.UpdatedAt, e.LastAccessed = fromUnix(unixOrZero(e.Timestamp)), fromUnix(unixOrZero(e.UpdatedAt)), fromUnix(unixOrZero(e.LastAccessed))
	e.Tags, e.AutoLinks = decodeStrings(encodeStrings(e.Tags)), decodeStrings(encodeStrings(e.AutoLinks))
	e.SymbolIDs, e.FilePaths = decodeStrings(encodeStrings(e.SymbolIDs)), decodeStrings(encodeStrings(e.FilePaths))
	return s.putAuthored(AuthoredMemories, repoKey, e.ID, authoredMemoryEntry(e))
}

func (s *AuthoredStore) DeleteMemory(repoKey, id string) error {
	return s.deleteAuthored(AuthoredMemories, repoKey, id)
}

func (s *AuthoredStore) TrimMemories(repoKey string, cap int) error {
	return s.mutateAuthored([]authoredRead{{kind: AuthoredMemories, repo: repoKey}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		type candidate struct {
			record  AuthoredRecord
			created int64
			low     bool
		}
		var candidates []candidate
		total := 0
		for _, record := range records {
			if record.Kind != AuthoredMemories || record.RepoKey != repoKey || record.Tombstone {
				continue
			}
			total++
			var row authoredMemoryEntry
			if err := decodeAuthoredJSON(record.Data, &row); err != nil {
				return nil, err
			}
			if !row.Pinned {
				candidates = append(candidates, candidate{record, unixOrZero(row.Timestamp), row.Importance <= 2})
			}
		}
		if total <= cap {
			return nil, nil
		}
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].low != candidates[j].low {
				return candidates[i].low
			}
			if candidates[i].created != candidates[j].created {
				return candidates[i].created < candidates[j].created
			}
			return candidates[i].record.ID < candidates[j].record.ID
		})
		var updates []AuthoredRecord
		for _, row := range candidates[:min(total-cap, len(candidates))] {
			record := row.record
			record.Revision++
			record.Tombstone, record.Data = true, nil
			updates = append(updates, record)
		}
		return updates, nil
	})
}
