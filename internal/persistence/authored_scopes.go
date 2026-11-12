package persistence

func (s *AuthoredStore) LoadScopes() ([]ScopeRow, error) {
	records, err := s.loadAuthored(AuthoredScopes, "")
	if err != nil {
		return nil, err
	}
	var rows []ScopeRow
	for _, record := range records {
		var row authoredScopeRow
		if err := decodeAuthoredJSON(record.Data, &row); err != nil {
			return nil, err
		}
		rows = append(rows, ScopeRow(row))
	}
	return rows, nil
}

func (s *AuthoredStore) UpsertScope(row ScopeRow) error {
	row.Repos, row.Paths = decodeStrings(encodeStrings(row.Repos)), decodeStrings(encodeStrings(row.Paths))
	return s.putAuthored(AuthoredScopes, "", row.Name, authoredScopeRow(row))
}

func (s *AuthoredStore) DeleteScope(name string) error {
	return s.deleteAuthored(AuthoredScopes, "", name)
}

func (s *AuthoredStore) ScopeCount() int {
	rows, err := s.LoadScopes()
	if err != nil {
		return 0
	}
	return len(rows)
}
