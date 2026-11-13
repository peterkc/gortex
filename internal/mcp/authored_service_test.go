package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/savings"
	"github.com/zzet/gortex/internal/testenv"
)

func TestAuthoredOwnerManagersShareCurrentSQLiteFilesWithoutImport(t *testing.T) {
	testenv.Sandbox(t)
	cache := platform.DataDir()
	repo := t.TempDir()
	notebookRoot := t.TempDir()
	scopeSource := filepath.Join(t.TempDir(), "scopes.json")
	t.Setenv("GORTEX_SCOPES_PATH", scopeSource)
	legacyDir := persistence.NotesDir(cache, repo)
	require.NoError(t, persistence.SaveNotes(legacyDir, &persistence.NoteStore{Entries: []persistence.NoteEntry{{ID: "legacy", Body: "not imported"}}}))
	legacyPath := filepath.Join(legacyDir, "notes.gob.gz")
	legacy, err := os.ReadFile(legacyPath)
	require.NoError(t, err)
	owner := persistence.NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(persistence.DefaultSidecarPath(cache))
	globals := owner.Sidecar(persistence.DefaultSidecarPath(platform.MemoriesDir()))
	key := persistence.RepoCacheKey(repo)
	require.NoError(t, records.UpsertNote(key, persistence.NoteEntry{ID: "existing", Body: "note"}))
	require.NoError(t, records.UpsertMemory(key, persistence.MemoryEntry{ID: "same", Body: "workspace"}))
	globalKey := persistence.RepoCacheKey("global")
	require.NoError(t, globals.UpsertMemory(globalKey, persistence.MemoryEntry{ID: "same", Body: "global"}))
	srv := &Server{}
	_ = srv.InitAuthored(owner, cache, repo, notebookRoot)
	require.Same(t, records, srv.notes.sidecar)
	require.Same(t, records, srv.memories.sidecar)
	require.Same(t, records, srv.promotedTools.sidecar)
	require.Same(t, globals, srv.globalMemories.sidecar)
	paths, err := owner.AuthoredPaths()
	require.NoError(t, err)
	require.Same(t, owner.Sidecar(persistence.DefaultSidecarPath(paths.DataDir)), srv.notebook.sidecar)
	notes := srv.notes.Query(NoteQueryFilter{})
	require.Len(t, notes, 1)
	require.Equal(t, "existing", notes[0].ID)
	require.Equal(t, "workspace", srv.memories.allEntries()[0].Body)
	require.Equal(t, "global", srv.globalMemories.allEntries()[0].Body)
	require.Same(t, owner.Sidecar(persistence.DefaultSidecarPath(filepath.Dir(scopeSource))), srv.scopeStoreOrInit().sidecar)
	require.NoError(t, srv.scopeStoreOrInit().put(SavedScope{Name: "scope", Repos: []string{"r"}}))
	rows, err := owner.Sidecar(persistence.DefaultSidecarPath(filepath.Dir(scopeSource))).LoadScopes()
	require.NoError(t, err)
	require.Equal(t, []persistence.ScopeRow{{Name: "scope", Repos: []string{"r"}}}, rows)
	after, err := os.ReadFile(legacyPath)
	require.NoError(t, err)
	require.Equal(t, legacy, after)
	_, err = os.Stat(legacyPath + ".bak")
	require.True(t, os.IsNotExist(err))
	require.NoError(t, owner.Close())
	_, err = srv.notes.Save(persistence.NoteEntry{ID: "late", Body: "refused"})
	require.ErrorIs(t, err, persistence.ErrAuthoredServiceClosed)
}

func TestAuthoredReportResetUsesRealDaemonLedgerAndRefusesEmbedded(t *testing.T) {
	testenv.Sandbox(t)
	srv, _ := setupTestServer(t)
	require.ErrorContains(t, srv.ResetSavings(), "requires the daemon")
	data := platform.DataDir()
	repo := t.TempDir()
	owner := persistence.NewAuthoredService(data)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	_ = srv.InitAuthored(owner, data, repo, t.TempDir())
	records := owner.Sidecar(persistence.DefaultSidecarPath(data))
	require.NoError(t, records.AddSavingsObservations([]persistence.SavingsEvent{{TS: time.Now(), Tool: "committed", Saved: 4}}))
	ledger := savings.NewWithRecords(records)
	t.Cleanup(func() { require.NoError(t, ledger.Close()) })
	srv.InitSavings(ledger, repo)
	ledger.AddObservation(savings.Observation{Tool: "buffered", Saved: 8})
	require.Equal(t, 1, ledger.Pending())
	require.NoError(t, srv.ResetSavings())
	require.Zero(t, ledger.Pending())
	totals, _, _, err := records.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, totals)
}
