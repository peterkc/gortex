package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/savings"
	"github.com/zzet/gortex/internal/testenv"
)

// Exercise both actual protocol surfaces, not callTool's direct handlers.
func TestDaemonAuthoredReadFailureRecoveryProtocol(t *testing.T) {
	for _, target := range []string{"workspace", "global", "notebook", "scopes"} {
		t.Run(target, func(t *testing.T) {
			testenv.Sandbox(t)
			srv, repo := setupTestServer(t)
			cache := platform.DataDir()
			notebookRoot := t.TempDir()
			dataDir := t.TempDir()
			scopeSource := filepath.Join(t.TempDir(), "scopes.json")
			t.Setenv("GORTEX_SCOPES_PATH", scopeSource)
			paths := map[string]string{"workspace": persistence.DefaultSidecarPath(cache), "global": persistence.DefaultSidecarPath(platform.MemoriesDir()), "notebook": persistence.DefaultSidecarPath(dataDir), "scopes": persistence.DefaultSidecarPath(filepath.Dir(scopeSource))}
			key := persistence.RepoCacheKey(repo)
			at := time.Unix(1700000000, 0).UTC()
			seedOwner := persistence.NewAuthoredService(dataDir)
			for kind, path := range paths {
				seed := seedOwner.Sidecar(path)
				switch kind {
				case "workspace":
					require.NoError(t, seed.UpsertNote(key, persistence.NoteEntry{ID: "note", Body: "retained note", Timestamp: at, UpdatedAt: at}))
					require.NoError(t, seed.UpsertMemory(key, persistence.MemoryEntry{ID: "memory", Body: "retained workspace memory", Timestamp: at, UpdatedAt: at}))
					require.NoError(t, seed.AddSavingsObservations([]persistence.SavingsEvent{{Tool: "seed", Saved: 321, Returned: 10, TS: at}}))
				case "global":
					require.NoError(t, seed.UpsertMemory(persistence.RepoCacheKey("global"), persistence.MemoryEntry{ID: "global", Body: "retained global memory", Timestamp: at, UpdatedAt: at}))
				case "notebook":
					require.NoError(t, seed.UpsertNotebook(persistence.RepoCacheKey(notebookRoot), persistence.NotebookRow{ID: "book", Body: "retained notebook", Title: "book", Created: at, Updated: at}))
				case "scopes":
					require.NoError(t, seed.UpsertScope(persistence.ScopeRow{Name: "retained-scope", Repos: []string{"repo"}}))
				}
				require.NoError(t, seed.Close())
			}
			require.NoError(t, seedOwner.Close())
			nativePaths, err := persistence.ResolveAuthoredPaths(dataDir)
			require.NoError(t, err)
			held := nativePaths.DB + ".held"
			require.NoError(t, os.Rename(nativePaths.DB, held))
			require.NoError(t, os.WriteFile(nativePaths.DB, []byte("blocked native DB directory"), 0o600))
			blocked := true
			clearFault := func() {
				if blocked {
					require.NoError(t, os.Remove(nativePaths.DB))
					require.NoError(t, os.Rename(held, nativePaths.DB))
					blocked = false
				}
			}
			t.Cleanup(clearFault)
			owner := persistence.NewAuthoredService(dataDir)
			t.Cleanup(func() { require.NoError(t, owner.Close()) })
			_ = srv.InitAuthored(owner, cache, repo, notebookRoot)
			if target == "scopes" {
				_ = srv.scopeStoreOrInit()
			}
			ledger := savings.NewWithRecords(owner.Sidecar(paths["workspace"]))
			t.Cleanup(func() { _ = ledger.Close() })
			srv.InitSavings(ledger, repo)
			legacyCtx := WithSessionID(context.Background(), "authored-legacy")
			facadeCtx := WithSessionID(context.Background(), "authored-facade")
			legacyCall := facadeFrameCaller(t, srv, legacyCtx)
			facadeCall := facadeFrameCaller(t, srv, facadeCtx)
			srv.NoteSessionToolPolicy("authored-legacy", "full", "hide")
			srv.NoteSessionToolPolicy("authored-facade", FacadeSurfaceVersion, "hide")
			name, operation, want := "query_notes", "notes", "retained note"
			legacyArgs := map[string]any{"format": "json"}
			facadeOptions := map[string]any{}
			if target == "workspace" {
				legacyArgs["session_id"] = "all"
				facadeOptions["session_id"] = "all"
			}
			switch target {
			case "global":
				name, operation, want = "query_memories", "memories", "retained global memory"
				legacyArgs["scope"] = "global"
				facadeOptions["scope"] = "global"
			case "notebook":
				name, operation, want = "notebook_list", "notebook_list", "book"
			case "scopes":
				name, operation, want = "list_scopes", "scopes", "retained-scope"
			}
			for _, tool := range []string{name, "query_memories", "save_note", "why", "search_symbols", "graph_stats"} {
				srv.EnsureToolPromoted(tool)
			}
			failed := legacyCall(1, name, legacyArgs)
			require.True(t, failed.IsError, toolResultText(failed))
			cause := owner.Sidecar(paths[target]).OpenError()
			require.Error(t, cause)
			require.Contains(t, toolResultText(failed), cause.Error())
			if target == "workspace" {
				require.Error(t, srv.notes.loadErr)
				require.Error(t, srv.memories.loadErr)
			}
			if target == "global" {
				require.Error(t, srv.globalMemories.loadErr)
			}
			if target == "notebook" {
				require.Error(t, srv.notebook.loadErr)
			}
			if target == "scopes" {
				require.Error(t, srv.scopeStoreOrInit().loadErr)
			}
			facade := "recall"
			if target == "scopes" {
				facade = "workspace"
			}
			facadeArgs := map[string]any{"operation": operation, "options": facadeOptions, "output": map[string]any{"format": "json"}}
			failedFacade := facadeCall(1, facade, facadeArgs)
			require.True(t, failedFacade.IsError, toolResultText(failedFacade))
			require.Contains(t, toolResultText(failedFacade), cause.Error())
			rejected := legacyCall(1, "save_note", map[string]any{"body": "must not become cached", "format": "json"})
			require.True(t, rejected.IsError, toolResultText(rejected))
			require.Contains(t, toolResultText(rejected), cause.Error())
			require.Empty(t, srv.notes.Query(NoteQueryFilter{TextSearch: "must not become cached"}))
			why := legacyCall(1, "why", map[string]any{"id": "helper", "format": "json"})
			require.True(t, why.IsError, toolResultText(why))
			require.Contains(t, toolResultText(why), cause.Error())
			graph := legacyCall(1, "search_symbols", map[string]any{"query": "helper", "format": "json"})
			require.False(t, graph.IsError, toolResultText(graph))
			require.Contains(t, toolResultText(graph), "helper")
			stats := legacyCall(1, "graph_stats", map[string]any{"format": "json"})
			require.False(t, stats.IsError, toolResultText(stats))
			var out map[string]any
			require.NoError(t, json.Unmarshal([]byte(toolResultText(stats)), &out))
			require.Greater(t, out["total_nodes"].(float64), float64(0))
			require.Equal(t, map[string]any{"error": cause.Error()}, out["cumulative_savings"], "authored failure must not publish zero totals")
			clearFault()
			recovered := legacyCall(1, name, legacyArgs)
			require.False(t, recovered.IsError, toolResultText(recovered))
			require.Contains(t, toolResultText(recovered), want)
			for _, scope := range []string{"workspace", "global"} {
				memories := legacyCall(1, "query_memories", map[string]any{"scope": scope, "format": "json"})
				require.False(t, memories.IsError, toolResultText(memories))
				require.Contains(t, toolResultText(memories), "retained "+scope+" memory")
			}
			recoveredFacade := facadeCall(1, facade, facadeArgs)
			require.False(t, recoveredFacade.IsError, toolResultText(recoveredFacade))
			require.Contains(t, toolResultText(recoveredFacade), want)
			stats = legacyCall(1, "graph_stats", map[string]any{"format": "json"})
			require.False(t, stats.IsError, toolResultText(stats))
			require.NoError(t, json.Unmarshal([]byte(toolResultText(stats)), &out))
			cumulative := out["cumulative_savings"].(map[string]any)
			require.NotContains(t, cumulative, "error")
			require.GreaterOrEqual(t, cumulative["tokens_saved"].(float64), float64(321))
			saved := legacyCall(1, "save_note", map[string]any{"body": "after recovery", "format": "json"})
			require.False(t, saved.IsError, toolResultText(saved))
			require.NoError(t, ledger.Close())
			require.NoError(t, owner.Close())
			late := legacyCall(1, name, legacyArgs)
			require.True(t, late.IsError, toolResultText(late))
			require.Contains(t, toolResultText(late), persistence.ErrAuthoredServiceClosed.Error())
			freshOwner := persistence.NewAuthoredService(dataDir)
			t.Cleanup(func() { require.NoError(t, freshOwner.Close()) })
			fresh := &Server{}
			_ = fresh.InitAuthored(freshOwner, cache, repo, notebookRoot)
			require.Len(t, fresh.notes.Query(NoteQueryFilter{TextSearch: "after recovery"}), 1)
		})
	}
}

func TestDaemonAuthoredGuardCoversRegisteredFamilies(t *testing.T) {
	srv, _ := setupTestServer(t)
	owner := persistence.NewAuthoredService(t.TempDir())
	require.NoError(t, owner.Close())
	srv.authoredOwner = owner
	names := []string{"save_note", "query_notes", "distill_session", "store_memory", "query_memories", "surface_memories", "check_onboarding_performed", "edit_memory", "rename_memory", "notebook_save", "notebook_find", "notebook_list", "notebook_show", "notebook_used", "save_scope", "list_scopes", "delete_scope", "suppress_finding", "replay_episode", "why"}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			called := false
			tool := mcpgo.NewTool(name)
			guarded := srv.prepareTool(&tool, func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				called = true
				return mcpgo.NewToolResultText("called"), nil
			})
			req := mcpgo.CallToolRequest{}
			req.Params.Name = name
			result, err := guarded(context.Background(), req)
			require.NoError(t, err)
			require.True(t, result.IsError, toolResultText(result))
			require.Contains(t, toolResultText(result), persistence.ErrAuthoredServiceClosed.Error())
			require.False(t, called)
		})
	}
	// Registration-time nil owners also refuse at call time under D26.
	srv.authoredOwner = nil
	called := false
	tool := mcpgo.NewTool("query_notes")
	handler := srv.prepareTool(&tool, func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		called = true
		return mcpgo.NewToolResultText("legacy"), nil
	})
	result, err := handler(context.Background(), mcpgo.CallToolRequest{})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, toolResultText(result), ErrAuthoredRequiresDaemon.Error())
	require.False(t, called)
}

type initialNotesFault struct {
	noteRecords
	failed atomic.Bool
	loads  atomic.Int32
	cause  error
}

func (r *initialNotesFault) LoadNotesRows(key string) ([]persistence.NoteEntry, error) {
	r.loads.Add(1)
	if r.failed.Load() {
		return []persistence.NoteEntry{{ID: "partial", Body: "must not be cached"}}, r.cause
	}
	return r.noteRecords.LoadNotesRows(key)
}

func TestDaemonAuthoredCacheRecoveryIsSerializedAndDoesNotReloadHealthyCaches(t *testing.T) {
	testenv.Sandbox(t)
	owner := persistence.NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	cache, repo := platform.DataDir(), t.TempDir()
	key := persistence.RepoCacheKey(repo)
	records := owner.Sidecar(persistence.DefaultSidecarPath(cache))
	require.NoError(t, records.UpsertNote(key, persistence.NoteEntry{ID: "kept", Body: "complete cache"}))
	srv := &Server{}
	_ = srv.InitAuthored(owner, cache, repo, "")
	fault := &initialNotesFault{noteRecords: records, cause: errors.New("initial notes load fault")}
	fault.failed.Store(true)
	srv.notes = newNotesManagerFromRecords(fault, key)
	require.Zero(t, srv.notes.Count(), "partial rows on failure retain the old constructor policy")
	require.ErrorIs(t, srv.notes.loadErr, fault.cause)
	require.ErrorIs(t, srv.ensureAuthoredAvailable(), fault.cause)
	fault.failed.Store(false)
	before := fault.loads.Load()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() { errs <- srv.ensureAuthoredAvailable() })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, before+1, fault.loads.Load(), "one complete reload is published under the cache lock")
	entries := srv.notes.Query(NoteQueryFilter{})
	require.Len(t, entries, 1)
	require.Equal(t, "kept", entries[0].ID)
	require.Equal(t, "complete cache", entries[0].Body)
	// A change made behind a healthy cache is deliberately not a reason to scan
	// and replace it on every tool entry; normal SQLite cache policy stays intact.
	require.NoError(t, records.UpsertNote(key, persistence.NoteEntry{ID: "external", Body: "not a cache recovery"}))
	require.NoError(t, srv.ensureAuthoredAvailable())
	require.Equal(t, before+1, fault.loads.Load())
	require.Equal(t, 1, srv.notes.Count())
}

// A snapshot can fail after its handle opened. This is still unavailable
// authored data, not valid zero-valued totals in an otherwise healthy graph.
type failedSavingsSnapshot struct {
	*persistence.AuthoredSidecar
	cause error
}

func (r *failedSavingsSnapshot) SavingsTotals() (map[string]persistence.SavingsTotalsRow, time.Time, time.Time, error) {
	return nil, time.Time{}, time.Time{}, r.cause
}
func TestDaemonGraphStatsSnapshotFailureDoesNotPublishZeros(t *testing.T) {
	testenv.Sandbox(t)
	srv, _ := setupTestServer(t)
	owner := persistence.NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, owner.EnsureAvailable())
	cause := errors.New("authored totals read fault")
	ledger := savings.NewWithRecords(&failedSavingsSnapshot{AuthoredSidecar: records, cause: cause})
	t.Cleanup(func() { require.NoError(t, ledger.Close()) })
	srv.authoredOwner = owner
	srv.InitSavings(ledger, "")
	result, err := srv.handleGraphStats(context.Background(), mcpgo.CallToolRequest{})
	require.NoError(t, err)
	require.False(t, result.IsError)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &out))
	require.Greater(t, out["total_nodes"].(float64), float64(0))
	require.Equal(t, map[string]any{"error": "savings totals read: " + cause.Error()}, out["cumulative_savings"])
}

type countedScopeLoad struct {
	*persistence.AuthoredSidecar
	loads int
}

func (r *countedScopeLoad) LoadScopes() ([]persistence.ScopeRow, error) {
	r.loads++
	return r.AuthoredSidecar.LoadScopes()
}
func TestDaemonLazyScopeFailedInitialLoadDoesNotRetryTwiceInOneCall(t *testing.T) {
	owner := persistence.NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	path := filepath.Join(t.TempDir(), "sidecar.sqlite")
	require.NoError(t, os.Mkdir(path, 0o700))
	records := &countedScopeLoad{AuthoredSidecar: owner.Sidecar(path)}
	st := newScopeStoreFromRecords(records)
	require.Error(t, st.loadErr)
	require.Equal(t, 1, records.loads)
	srv := &Server{authoredOwner: owner}
	srv.scopesOnce.Do(func() { srv.scopes = st })
	require.ErrorIs(t, srv.ensureAuthoredScopes(), records.OpenError())
	require.Equal(t, 1, records.loads, "lazy initial failure is refused, not retried within this call")
}

func TestDaemonSavedScopeRequestResolutionPreservesStorageCause(t *testing.T) {
	testDaemonSavedScopeCause(t, func(s *Server, req mcpgo.CallToolRequest) error {
		_, err := s.resolveScopeForRequest(context.Background(), req, IntentLocate)
		return err
	})
}
func TestDaemonSavedScopeRepoFilterPreservesStorageCause(t *testing.T) {
	testDaemonSavedScopeCause(t, func(s *Server, req mcpgo.CallToolRequest) error {
		_, err := s.resolveRepoFilter(context.Background(), req)
		return err
	})
}
func testDaemonSavedScopeCause(t *testing.T, lookup func(*Server, mcpgo.CallToolRequest) error) {
	t.Helper()
	testenv.Sandbox(t)
	srv, _ := setupTestServer(t)
	path := filepath.Join(t.TempDir(), "sidecar.sqlite")
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(filepath.Dir(path), "scopes.json"))
	dataDir := t.TempDir()
	seedOwner := persistence.NewAuthoredService(dataDir)
	require.NoError(t, seedOwner.Sidecar(path).UpsertScope(persistence.ScopeRow{Name: "kept", Repos: []string{"repo"}}))
	require.NoError(t, seedOwner.Close())
	nativePaths, err := persistence.ResolveAuthoredPaths(dataDir)
	require.NoError(t, err)
	held := nativePaths.DB + ".held"
	require.NoError(t, os.Rename(nativePaths.DB, held))
	require.NoError(t, os.WriteFile(nativePaths.DB, []byte("blocked native DB directory"), 0o600))
	owner := persistence.NewAuthoredService(dataDir)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	srv.authoredOwner = owner
	_ = srv.scopeStoreOrInit()
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{"scope": "kept"}
	err = lookup(srv, req)
	require.Error(t, err)
	cause := owner.Sidecar(path).OpenError()
	require.Error(t, cause)
	require.ErrorIs(t, err, cause)
	require.NotContains(t, err.Error(), "unknown scope")
	// No saved-scope dependency: the same graph resolver remains usable.
	require.NoError(t, lookup(srv, mcpgo.CallToolRequest{}))
	require.NoError(t, os.Remove(nativePaths.DB))
	require.NoError(t, os.Rename(held, nativePaths.DB))
	require.NoError(t, lookup(srv, req), "the existing saved scope recovers without restarting")
}
