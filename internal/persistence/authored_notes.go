package persistence

import "sort"

func (s *AuthoredStore) LoadNotesRows(repoKey string) ([]NoteEntry, error) {
	records, err := s.loadAuthored(AuthoredNotes, repoKey)
	if err != nil {
		return nil, err
	}
	var rows []NoteEntry
	for _, record := range records {
		var row authoredNoteEntry
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		rows = append(rows, NoteEntry(row))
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

func (s *AuthoredStore) UpsertNote(repoKey string, e NoteEntry) error {
	e.Timestamp, e.UpdatedAt = fromUnix(unixOrZero(e.Timestamp)), fromUnix(unixOrZero(e.UpdatedAt))
	e.Tags, e.AutoLinks = decodeStrings(encodeStrings(e.Tags)), decodeStrings(encodeStrings(e.AutoLinks))
	return s.putAuthored(AuthoredNotes, repoKey, e.ID, authoredNoteEntry(e))
}

func (s *AuthoredStore) DeleteNote(repoKey, id string) error {
	return s.deleteAuthored(AuthoredNotes, repoKey, id)
}

func (s *AuthoredStore) TrimNotes(repoKey string, cap int) error {
	return s.mutateAuthored([]authoredRead{{kind: AuthoredNotes, repo: repoKey}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		type candidate struct {
			record  AuthoredRecord
			created int64
		}
		var candidates []candidate
		total := 0
		for _, record := range records {
			if record.Kind != AuthoredNotes || record.RepoKey != repoKey || record.Tombstone {
				continue
			}
			total++
			var row authoredNoteEntry
			if err := decodeAuthoredJSON(record.Data, &row); err != nil {
				return nil, err
			}
			if !row.Pinned {
				candidates = append(candidates, candidate{record, unixOrZero(row.Timestamp)})
			}
		}
		if total <= cap {
			return nil, nil
		}
		sort.Slice(candidates, func(i, j int) bool {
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
