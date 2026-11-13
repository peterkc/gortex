package persistence

import "time"

func (r *AuthoredSidecar) LoadNotesRows(repo string) ([]NoteEntry, error) {
	var result []NoteEntry
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.LoadNotesRows(repo)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) DeleteNote(repo, id string) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.DeleteNote(repo, id) })
}

func (r *AuthoredSidecar) UpsertNote(repo string, row NoteEntry) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.UpsertNote(repo, row) })
}

func (r *AuthoredSidecar) TrimNotes(repo string, max int) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.TrimNotes(repo, max) })
}

func (r *AuthoredSidecar) PrefixSymbolIDs(repo string, rewrite SymbolIDRewriter) (int, error) {
	if repo == "" || rewrite == nil {
		return 0, nil
	}
	var result int
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.PrefixSymbolIDs(repo, rewrite)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) LoadMemoriesRows(repo string) ([]MemoryEntry, error) {
	var result []MemoryEntry
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.LoadMemoriesRows(repo)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) DeleteMemory(repo, id string) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.DeleteMemory(repo, id) })
}

func (r *AuthoredSidecar) UpsertMemory(repo string, row MemoryEntry) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.UpsertMemory(repo, row) })
}

func (r *AuthoredSidecar) TrimMemories(repo string, max int) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.TrimMemories(repo, max) })
}

func (r *AuthoredSidecar) UpsertNotebook(repo string, row NotebookRow) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.UpsertNotebook(repo, row) })
}

func (r *AuthoredSidecar) DeleteNotebook(repo, id string) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.DeleteNotebook(repo, id) })
}

func (r *AuthoredSidecar) LoadNotebookRows(repo string) ([]NotebookRow, error) {
	var result []NotebookRow
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.LoadNotebookRows(repo)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) NotebookPrune(repo string, before time.Time) error {
	if unixOrZero(before) == 0 {
		return nil
	}
	return r.withSidecar(func(s *AuthoredStore) error { return s.NotebookPrune(repo, before) })
}

func (r *AuthoredSidecar) BumpSessionEpoch(repo string) (int64, error) {
	var result int64
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.BumpSessionEpoch(repo)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) LoadPromotedTools(repo string) ([]PromotedToolEntry, error) {
	var result []PromotedToolEntry
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.LoadPromotedTools(repo)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) DeletePromotedTool(repo, tool string) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.DeletePromotedTool(repo, tool) })
}

func (r *AuthoredSidecar) UpsertPromotedTool(repo string, row PromotedToolEntry) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.UpsertPromotedTool(repo, row) })
}

func (r *AuthoredSidecar) LoadScopes() ([]ScopeRow, error) {
	var result []ScopeRow
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.LoadScopes()
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) UpsertScope(row ScopeRow) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.UpsertScope(row) })
}

func (r *AuthoredSidecar) DeleteScope(name string) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.DeleteScope(name) })
}

func (r *AuthoredSidecar) UpsertSuppression(repo string, row SuppressionEntry) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.UpsertSuppression(repo, row) })
}

func (r *AuthoredSidecar) BumpSuppressionHit(repo, id string, at time.Time) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.BumpSuppressionHit(repo, id, at) })
}

func (r *AuthoredSidecar) LoadSuppressions(repo string) ([]SuppressionEntry, error) {
	var result []SuppressionEntry
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.LoadSuppressions(repo)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) DeleteSuppression(repo, id string) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.DeleteSuppression(repo, id) })
}

func (r *AuthoredSidecar) SavingsEventsSince(since time.Time) ([]SavingsEvent, error) {
	var result []SavingsEvent
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.SavingsEventsSince(since)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) ImportLegacySavings(totals map[string]SavingsTotalsRow, first, last time.Time, events []SavingsEvent) error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.ImportLegacySavings(totals, first, last, events) })
}

func (r *AuthoredSidecar) SavingsToolTotals(since time.Time) ([]SavingsToolRow, error) {
	var result []SavingsToolRow
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.SavingsToolTotals(since)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) SavingsModelTotals(since time.Time) ([]SavingsDimRow, error) {
	var result []SavingsDimRow
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.SavingsModelTotals(since)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) SavingsClientTotals(since time.Time) ([]SavingsDimRow, error) {
	var result []SavingsDimRow
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.SavingsClientTotals(since)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) ResetSavings() error {
	return r.withSidecar(func(s *AuthoredStore) error { return s.ResetSavings() })
}

func (r *AuthoredSidecar) CLIEventsSince(since time.Time) ([]CLIEvent, error) {
	var result []CLIEvent
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.CLIEventsSince(since)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) CLIEventsBySession(session string) ([]CLIEvent, error) {
	var result []CLIEvent
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		result, err = s.CLIEventsBySession(session)
		return err
	})
	return result, err
}

func (r *AuthoredSidecar) GetNotebookRow(repo, id string) (NotebookRow, bool) {
	var row NotebookRow
	var found bool
	_ = r.withSidecar(func(s *AuthoredStore) error { row, found = s.GetNotebookRow(repo, id); return nil })
	return row, found
}

func (r *AuthoredSidecar) LoadSuppression(repo, id string) (SuppressionEntry, bool) {
	var row SuppressionEntry
	var found bool
	_ = r.withSidecar(func(s *AuthoredStore) error { row, found = s.LoadSuppression(repo, id); return nil })
	return row, found
}

func (r *AuthoredSidecar) SavingsLegacyImportDone() bool {
	var done bool
	_ = r.withSidecar(func(s *AuthoredStore) error { done = s.SavingsLegacyImportDone(); return nil })
	return done
}

func (r *AuthoredSidecar) SavingsTotals() (map[string]SavingsTotalsRow, time.Time, time.Time, error) {
	var totals map[string]SavingsTotalsRow
	var first, last time.Time
	err := r.withSidecar(func(s *AuthoredStore) error {
		var err error
		totals, first, last, err = s.SavingsTotals()
		return err
	})
	return totals, first, last, err
}

// ApplyAccounting is shared by the daemon ledger and the later drop importer.
func (r *AuthoredSidecar) ApplyAccounting(batch AccountingBatch) error {
	if len(batch.Savings)+len(batch.CLI)+len(batch.Drops) == 0 {
		return nil
	}
	return r.withSidecar(func(s *AuthoredStore) error { return s.ApplyAccounting(batch) })
}

func (r *AuthoredSidecar) AddSavingsObservations(events []SavingsEvent) error {
	return r.ApplyAccounting(AccountingBatch{Savings: events})
}

func (r *AuthoredSidecar) AddCLIEvent(ts time.Time, session, verb string) error {
	return r.ApplyAccounting(AccountingBatch{CLI: []CLIEvent{{TS: ts, SessionID: session, Verb: verb}}})
}
