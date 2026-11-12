package persistence

import (
	"encoding/json"
	"time"
)

func (s *AuthoredStore) PrefixSymbolIDs(repoKey string, rewrite SymbolIDRewriter) (int, error) {
	if s == nil || repoKey == "" || rewrite == nil {
		return 0, nil
	}
	total := 0
	err := s.mutateAuthored([]authoredRead{
		{kind: AuthoredNotes, repo: repoKey}, {kind: AuthoredSuppressions, repo: repoKey},
		{kind: AuthoredMemories, repo: repoKey}, {kind: AuthoredNotebooks, repo: repoKey},
		{AuthoredMigrationMarks, repoKey, []string{prefixSymbolIDsMark}},
	}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		total = 0
		mark := authoredPrior(records, AuthoredMigrationMarks, repoKey, prefixSymbolIDsMark)
		if mark.Revision > 0 && !mark.Tombstone {
			return nil, nil
		}
		changed := map[authoredKey]AuthoredRecord{}
		// Retain SQLite's table/column order, including two counts for a memory
		// whose symbol_ids and auto_links both change.
		for _, column := range []struct {
			kind  AuthoredKind
			field string
			array bool
		}{
			{AuthoredNotes, "symbol_id", false},
			{AuthoredSuppressions, "symbol_id", false},
			{AuthoredMemories, "symbol_ids", true},
			{AuthoredMemories, "auto_links", true},
			{AuthoredNotebooks, "symbol_ids", true},
		} {
			for _, original := range records {
				if original.Kind != column.kind || original.RepoKey != repoKey || original.Tombstone {
					continue
				}
				record := original
				if pending, ok := changed[record.key()]; ok {
					record = pending
				}
				var fields map[string]json.RawMessage
				if err := decodeAuthoredJSON(record.Data, &fields); err != nil {
					return nil, err
				}
				var ids []string
				if column.array {
					if err := json.Unmarshal(fields[column.field], &ids); err != nil {
						return nil, err
					}
				} else {
					var id string
					if err := json.Unmarshal(fields[column.field], &id); err != nil {
						return nil, err
					}
					if id == "" {
						continue
					}
					ids = []string{id}
				}
				modified := false
				for i, id := range ids {
					if next := rewrite(id); next != "" && next != id {
						ids[i] = next
						modified = true
					}
				}
				if !modified {
					continue
				}
				var value any = ids
				if !column.array {
					value = ids[0]
				}
				data, err := json.Marshal(value)
				if err != nil {
					return nil, err
				}
				fields[column.field] = data
				record.Data, err = json.Marshal(fields)
				if err != nil {
					return nil, err
				}
				changed[record.key()] = record
				total++
			}
		}
		updates := make([]AuthoredRecord, 0, len(changed)+1)
		for _, record := range changed {
			record.Revision++
			updates = append(updates, record)
		}
		mark, err := authoredUpdate(records, AuthoredMigrationMarks, repoKey, prefixSymbolIDsMark, AuthoredMigrationMark{DoneAt: time.Now().UTC().UnixNano()})
		return append(updates, mark), err
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}
