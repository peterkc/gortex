package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/testenv"
)

func TestEmbeddedAuthoredPublicConstructorsAndLazyScopesRefuse(t *testing.T) {
	testenv.Sandbox(t)
	root := t.TempDir()
	cache, repo := filepath.Join(root, "cache"), filepath.Join(root, "repo")
	scopeSource := filepath.Join(root, "scope", "scopes.json")
	t.Setenv("GORTEX_SCOPES_PATH", scopeSource)
	require.NoError(t, os.MkdirAll(filepath.Dir(scopeSource), 0700))
	require.NoError(t, os.WriteFile(scopeSource, []byte(`{"old":{"repos":["r"]}}`), 0600))
	notesDir := persistence.NotesDir(cache, repo)
	require.NoError(t, persistence.SaveNotes(notesDir, &persistence.NoteStore{Entries: []persistence.NoteEntry{{ID: "legacy", Body: "not imported"}}}))
	notebook := filepath.Join(repo, ".gortex", "notebook")
	require.NoError(t, os.MkdirAll(notebook, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(notebook, "old.md"), []byte("---\nid: old\n---\nnot imported\n"), 0600))
	legacy := []string{scopeSource, filepath.Join(notesDir, "notes.gob.gz"), filepath.Join(notebook, "old.md")}
	before := map[string][]byte{}
	for _, path := range legacy {
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		before[path] = b
	}
	aliases := []string{cache}
	alias := filepath.Join(root, "alias")
	require.NoError(t, os.MkdirAll(cache, 0700))
	require.NoError(t, os.Symlink(cache, alias))
	aliases = append(aliases, alias, "")
	srv := &Server{}
	for _, selected := range aliases {
		for range 2 {
			require.ErrorIs(t, srv.InitNotes(selected, repo), ErrAuthoredRequiresDaemon)
			require.ErrorIs(t, srv.InitMemories(selected, repo), ErrAuthoredRequiresDaemon)
			require.ErrorIs(t, srv.InitNotebook(repo), ErrAuthoredRequiresDaemon)
			require.ErrorIs(t, srv.InitSuppressions(selected, repo), ErrAuthoredRequiresDaemon)
			require.ErrorIs(t, srv.InitLearnedTools(selected, repo), ErrAuthoredRequiresDaemon)
			require.ErrorIs(t, srv.InitAuthored(nil, selected, repo, repo), ErrAuthoredRequiresDaemon)
		}
	}
	require.ErrorIs(t, srv.MigrateSymbolAnchors(nil), ErrAuthoredRequiresDaemon)
	require.ErrorIs(t, srv.RecordLearnedPromotion("get_architecture", ""), ErrAuthoredRequiresDaemon)
	require.ErrorIs(t, srv.NoteToolUse("get_architecture", "", true), ErrAuthoredRequiresDaemon)
	require.ErrorIs(t, srv.ensureAuthoredScopeAvailable(), ErrAuthoredRequiresDaemon)
	st := srv.scopeStoreOrInit()
	require.ErrorIs(t, st.loadErr, ErrAuthoredRequiresDaemon)
	require.ErrorIs(t, st.put(SavedScope{Name: "must not save", Repos: []string{"r"}}), ErrAuthoredRequiresDaemon)
	removed, err := st.remove("absent")
	require.ErrorIs(t, err, ErrAuthoredRequiresDaemon)
	require.False(t, removed)
	require.Empty(t, st.byName)
	require.Same(t, st, srv.scopeStoreOrInit())
	require.Nil(t, srv.notes)
	require.Nil(t, srv.memories)
	require.Nil(t, srv.globalMemories)
	require.Nil(t, srv.notebook)
	require.Nil(t, srv.suppressions)
	require.Nil(t, srv.promotedTools)
	for _, path := range legacy {
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, before[path], b)
		_, err = os.Stat(path + ".bak")
		require.True(t, os.IsNotExist(err))
	}
	for _, path := range []string{persistence.DefaultSidecarPath(cache), persistence.DefaultSidecarPath(filepath.Join(repo, ".gortex")), persistence.DefaultSidecarPath(filepath.Dir(scopeSource)), persistence.DefaultSidecarPath(platform.MemoriesDir())} {
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err), path)
	}
	paths, err := persistence.ResolveAuthoredPaths(platform.DataDir())
	require.NoError(t, err)
	_, err = os.Stat(paths.DB)
	require.True(t, os.IsNotExist(err))
}

func TestEmbeddedAuthoredRegisteredLegacyAndFacadeRefusals(t *testing.T) {
	testenv.Sandbox(t)
	srv, _ := setupTestServer(t)
	srv.authoredOwner = nil // this fixture is intentionally a real ownerless Server
	legacyCtx := WithSessionID(context.Background(), "embedded-legacy")
	facadeCtx := WithSessionID(context.Background(), "embedded-facade")
	legacy := facadeFrameCaller(t, srv, legacyCtx)
	facade := facadeFrameCaller(t, srv, facadeCtx)
	srv.NoteSessionToolPolicy("embedded-legacy", "full", "hide")
	srv.NoteSessionToolPolicy("embedded-facade", FacadeSurfaceVersion, "hide")
	cases := []struct {
		name string
		args map[string]any
	}{
		{"save_note", map[string]any{"body": "not saved"}},
		{"query_notes", map[string]any{"session_id": "all"}},
		{"distill_session", map[string]any{"session_id": "s"}},
		{"store_memory", map[string]any{"body": "not saved"}},
		{"query_memories", map[string]any{}},
		{"surface_memories", map[string]any{"task": "read", "mark_accessed": true}},
		{"check_onboarding_performed", map[string]any{}},
		{"edit_memory", map[string]any{"id": "m", "pattern": "x", "replacement": "y"}},
		{"rename_memory", map[string]any{"id": "m", "to_scope": "global"}},
		{"notebook_save", map[string]any{"title": "not saved", "body": "x"}},
		{"notebook_find", map[string]any{"query": "x"}},
		{"notebook_list", map[string]any{}},
		{"notebook_show", map[string]any{"id": "x"}},
		{"notebook_used", map[string]any{"id": "x"}},
		{"save_scope", map[string]any{"name": "s", "repos": "r"}},
		{"list_scopes", map[string]any{}},
		{"delete_scope", map[string]any{"name": "s"}},
		{"suppress_finding", map[string]any{"action": "list"}},
		{"suppress_finding", map[string]any{"action": "add", "rule": "x"}},
		{"suppress_finding", map[string]any{"action": "remove", "identity_key": "x"}},
		{"replay_episode", map[string]any{"symbol_id": "helper"}},
		{"why", map[string]any{"id": "helper"}},
		{"change_contract", map[string]any{"source": "symbols", "symbols": "helper", "ack": true}},
		{"change_contract", map[string]any{"source": "symbols", "symbols": "helper", "risk_gate": true}},
	}
	for i, tc := range cases {
		srv.EnsureToolPromoted(tc.name)
		result := legacy(i+1, tc.name, tc.args)
		require.True(t, result.IsError, tc.name+": "+toolResultText(result))
		require.Contains(t, toolResultText(result), ErrAuthoredRequiresDaemon.Error(), tc.name)
	}
	facadeCases := []struct {
		tool, op string
		options  map[string]any
	}{
		{"recall", "notes", map[string]any{}}, {"recall", "memories", map[string]any{}},
		{"recall", "surface", map[string]any{"task": "x"}}, {"recall", "notebook_list", map[string]any{}},
		{"recall", "notebook_show", map[string]any{"id": "x"}}, {"recall", "distill", map[string]any{"session_id": "s"}},
		{"remember", "note", map[string]any{"body": "not saved"}}, {"remember", "memory", map[string]any{"body": "not saved"}},
		{"remember", "notebook_used", map[string]any{"id": "x"}}, {"remember", "risk_ack", map[string]any{"source": "symbols", "symbols": "helper"}},
		{"workspace", "scopes", map[string]any{}}, {"workspace_admin", "save_scope", map[string]any{"name": "s", "repos": "r"}},
	}
	for i, tc := range facadeCases {
		result := facade(i+1, tc.tool, map[string]any{"operation": tc.op, "options": tc.options, "output": map[string]any{"format": "json"}})
		require.True(t, result.IsError, tc.tool+"/"+tc.op+": "+toolResultText(result))
		require.Contains(t, toolResultText(result), ErrAuthoredRequiresDaemon.Error())
	}
	for _, name := range []string{"search_symbols", "graph_stats"} {
		srv.EnsureToolPromoted(name)
	}
	graph := legacy(100, "search_symbols", map[string]any{"query": "helper", "format": "json"})
	require.False(t, graph.IsError, toolResultText(graph))
	require.Contains(t, toolResultText(graph), "helper")
	scoped := legacy(101, "search_symbols", map[string]any{"query": "helper", "scope": "saved", "format": "json"})
	require.True(t, scoped.IsError)
	require.Contains(t, toolResultText(scoped), ErrAuthoredRequiresDaemon.Error())
	stats := legacy(102, "graph_stats", map[string]any{"format": "json"})
	require.False(t, stats.IsError, toolResultText(stats))
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(stats)), &out))
	require.Greater(t, out["total_nodes"].(float64), float64(0))
	require.Equal(t, map[string]any{"error": ErrAuthoredRequiresDaemon.Error()}, out["cumulative_savings"])
	require.Nil(t, srv.notes)
	require.Nil(t, srv.memories)
	require.Nil(t, srv.notebook)
	require.Nil(t, srv.suppressions)
	paths, err := persistence.ResolveAuthoredPaths(platform.DataDir())
	require.NoError(t, err)
	_, err = os.Stat(paths.DB)
	require.True(t, os.IsNotExist(err))
}

func TestEmbeddedAuthoredDiscoveryRefusesDurableLearning(t *testing.T) {
	testenv.Sandbox(t)
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: "core", Mode: "defer"})
	srv.authoredOwner = nil
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{"query": "select:get_architecture", "promote": true}
	result, err := srv.handleToolsSearch(context.Background(), req)
	require.NoError(t, err)
	require.False(t, result.IsError, toolResultText(result))
	require.Contains(t, toolResultText(result), "Learned promotion not saved")
	require.Contains(t, toolResultText(result), ErrAuthoredRequiresDaemon.Error())
	require.True(t, srv.EnsureToolPromoted("get_architecture"), "ephemeral discovery remains usable")
	require.Zero(t, srv.LearnedToolCount())
	require.Empty(t, srv.LearnedToolNames())
	require.Nil(t, srv.promotedTools)
}

// Detaching an owner must not leave a lazy scope or cached manager capable of
// bypassing refusal. Existing DB/WAL and all bookkeeping bytes remain intact.
func TestEmbeddedAuthoredExistingDataAndOwnerRebind(t *testing.T) {
	testenv.Sandbox(t)
	srv, repo := setupTestServer(t)
	cache, notebook := platform.DataDir(), t.TempDir()
	t.Setenv("GORTEX_SCOPES_PATH", filepath.Join(t.TempDir(), "scopes.json"))
	owner := persistence.NewAuthoredService(cache)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	require.NoError(t, srv.InitAuthored(owner, cache, repo, notebook))
	records := owner.Sidecar(persistence.DefaultSidecarPath(cache))
	key := persistence.RepoCacheKey(repo)
	require.NoError(t, records.UpsertNote(key, persistence.NoteEntry{ID: "kept-note", Body: "kept"}))
	require.NoError(t, records.UpsertMemory(key, persistence.MemoryEntry{ID: "kept-memory", Body: "kept", AccessCount: 4}))
	require.NoError(t, records.UpsertSuppression(key, persistence.SuppressionEntry{IdentityKey: "kept-suppression", HitCount: 7}))
	book := owner.Sidecar(persistence.DefaultSidecarPath(filepath.Join(notebook, ".gortex")))
	require.NoError(t, book.UpsertNotebook(persistence.RepoCacheKey(notebook), persistence.NotebookRow{ID: "kept-book", Body: "kept", UsedCount: 9}))
	require.NoError(t, srv.ensureAuthoredScopeAvailable())
	require.NoError(t, srv.scopeStoreOrInit().put(SavedScope{Name: "kept-scope", Repos: []string{"r"}}))
	before := map[string][]byte{}
	for _, path := range []string{persistence.DefaultSidecarPath(cache), persistence.DefaultSidecarPath(platform.MemoriesDir()), persistence.DefaultSidecarPath(filepath.Join(notebook, ".gortex")), persistence.DefaultSidecarPath(filepath.Dir(scopesFilePath()))} {
		for _, suffix := range []string{"", "-wal"} {
			b, err := os.ReadFile(path + suffix)
			if os.IsNotExist(err) {
				continue
			}
			require.NoError(t, err)
			before[path+suffix] = b
		}
	}
	require.ErrorIs(t, srv.InitAuthored(nil, cache, repo, notebook), ErrAuthoredRequiresDaemon)
	require.ErrorIs(t, srv.ensureAuthoredScopeAvailable(), ErrAuthoredRequiresDaemon)
	require.ErrorIs(t, srv.RecordLearnedPromotion("get_architecture", ""), ErrAuthoredRequiresDaemon)
	require.ErrorIs(t, srv.MigrateSymbolAnchors(nil), ErrAuthoredRequiresDaemon)
	req := mcpgo.CallToolRequest{}
	req.Params.Name = "notebook_used"
	req.Params.Arguments = map[string]any{"id": "kept-book"}
	tool := mcpgo.NewTool("notebook_used")
	guarded := srv.prepareTool(&tool, srv.handleNotebookUsed)
	result, err := guarded(context.Background(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, toolResultText(result), ErrAuthoredRequiresDaemon.Error())
	require.ErrorIs(t, srv.scopeStoreOrInit().put(SavedScope{Name: "phantom"}), ErrAuthoredRequiresDaemon)
	for path, want := range before {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, got, path)
	}
	rows, err := records.LoadMemoriesRows(key)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, uint64(4), rows[0].AccessCount)
	suppression, ok := records.LoadSuppression(key, "kept-suppression")
	require.True(t, ok)
	require.EqualValues(t, 7, suppression.HitCount)
	books, err := book.LoadNotebookRows(persistence.RepoCacheKey(notebook))
	require.NoError(t, err)
	require.Len(t, books, 1)
	require.EqualValues(t, 9, books[0].UsedCount)
	require.NoError(t, srv.InitAuthored(owner, cache, repo, notebook))
	require.NoError(t, srv.ensureAuthoredAvailable())
	require.NoError(t, srv.ensureAuthoredScopeAvailable())
	require.Len(t, srv.notes.Query(NoteQueryFilter{}), 1)
	scope, ok := srv.lookupScope("kept-scope")
	require.True(t, ok)
	require.Equal(t, []string{"r"}, scope.Repos)
	require.Empty(t, srv.scopeStoreOrInit().byName["phantom"].Name)
}
