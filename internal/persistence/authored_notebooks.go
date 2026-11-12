package persistence

import (
	"sort"
	"time"
)

func (s *AuthoredStore) LoadNotebookRows(repoKey string) ([]NotebookRow, error) {
	records, err := s.loadAuthored(AuthoredNotebooks, repoKey)
	if err != nil {
		return nil, err
	}
	var rows []NotebookRow
	for _, record := range records {
		var row authoredNotebookRow
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		rows = append(rows, NotebookRow(row))
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := unixOrZero(rows[i].Updated), unixOrZero(rows[j].Updated)
		if a != b {
			return a > b
		}
		return rows[i].ID < rows[j].ID
	})
	return rows, nil
}

func (s *AuthoredStore) GetNotebookRow(repoKey, id string) (NotebookRow, bool) {
	_, records, err := s.snapshotAuthored([]authoredRead{{AuthoredNotebooks, repoKey, []string{id}}})
	if err != nil {
		return NotebookRow{}, false
	}
	for _, record := range records {
		if record.ID == id && !record.Tombstone {
			var row authoredNotebookRow
			if err := decodeAuthoredJSON(record.Data, &row); err != nil {
				return NotebookRow{}, false
			}
			return NotebookRow(row), true
		}
	}
	return NotebookRow{}, false
}

func (s *AuthoredStore) UpsertNotebook(repoKey string, row NotebookRow) error {
	row.Created, row.Updated, row.LastUsed = fromUnix(unixOrZero(row.Created)), fromUnix(unixOrZero(row.Updated)), fromUnix(unixOrZero(row.LastUsed))
	row.Tags, row.SymbolIDs = decodeStrings(encodeStrings(row.Tags)), decodeStrings(encodeStrings(row.SymbolIDs))
	return s.putAuthored(AuthoredNotebooks, repoKey, row.ID, authoredNotebookRow(row))
}

func (s *AuthoredStore) DeleteNotebook(repoKey, id string) error {
	return s.deleteAuthored(AuthoredNotebooks, repoKey, id)
}

func (s *AuthoredStore) NotebookPrune(repoKey string, cutoff time.Time) error {
	c := unixOrZero(cutoff)
	if c == 0 {
		return nil
	}
	return s.mutateAuthored([]authoredRead{{kind: AuthoredNotebooks, repo: repoKey}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		var updates []AuthoredRecord
		for _, record := range records {
			if record.Kind != AuthoredNotebooks || record.RepoKey != repoKey || record.Tombstone {
				continue
			}
			var row authoredNotebookRow
			if err := decodeAuthoredJSON(record.Data, &row); err != nil {
				return nil, err
			}
			stamp := unixOrZero(row.LastUsed)
			if stamp <= 0 {
				stamp = unixOrZero(row.Updated)
			}
			if stamp < c {
				record.Revision++
				record.Tombstone, record.Data = true, nil
				updates = append(updates, record)
			}
		}
		return updates, nil
	})
}
