package persistence

func (s *AuthoredStore) LoadPromotedTools(repoKey string) ([]PromotedToolEntry, error) {
	records, err := s.loadAuthored(AuthoredPromotedTools, repoKey)
	if err != nil {
		return nil, err
	}
	var rows []PromotedToolEntry
	for _, record := range records {
		var row authoredPromotedToolEntry
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		rows = append(rows, PromotedToolEntry(row))
	}
	return rows, nil
}

func (s *AuthoredStore) UpsertPromotedTool(repoKey string, row PromotedToolEntry) error {
	row.UpdatedAt = fromUnix(unixOrZero(row.UpdatedAt))
	return s.putAuthored(AuthoredPromotedTools, repoKey, row.Tool, authoredPromotedToolEntry(row))
}

func (s *AuthoredStore) DeletePromotedTool(repoKey, tool string) error {
	return s.deleteAuthored(AuthoredPromotedTools, repoKey, tool)
}

func (s *AuthoredStore) BumpSessionEpoch(repoKey string) (int64, error) {
	var value int64
	err := s.mutateAuthored([]authoredRead{{AuthoredToolSurfaceMeta, repoKey, []string{""}}}, func(records []AuthoredRecord) ([]AuthoredRecord, error) {
		prior := authoredPrior(records, AuthoredToolSurfaceMeta, repoKey, "")
		var epoch AuthoredSessionEpoch
		if prior.Revision > 0 && !prior.Tombstone {
			if err := decodeAuthoredJSON(prior.Data, &epoch); err != nil {
				return nil, err
			}
		}
		epoch.SessionEpoch++
		value = epoch.SessionEpoch
		update, err := authoredUpdate(records, AuthoredToolSurfaceMeta, repoKey, "", epoch)
		return []AuthoredRecord{update}, err
	})
	if err != nil {
		return 0, err
	}
	return value, nil
}
