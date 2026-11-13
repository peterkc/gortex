package serverstack

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/savings"
	"github.com/zzet/gortex/internal/testenv"
	"go.uber.org/zap"
)

func TestEmbeddedAuthoredSharedConstructionRestartAndAccounting(t *testing.T) {
	testenv.Sandbox(t)
	root := t.TempDir()
	cache := filepath.Join(root, "override")
	repo := filepath.Join(root, "repo")
	notesDir := persistence.NotesDir(cache, repo)
	require.NoError(t, persistence.SaveNotes(notesDir, &persistence.NoteStore{Entries: []persistence.NoteEntry{{ID: "legacy", Body: "must remain"}}}))
	notebook := filepath.Join(repo, ".gortex", "notebook")
	require.NoError(t, os.MkdirAll(notebook, 0700))
	source := filepath.Join(notebook, "legacy.md")
	require.NoError(t, os.WriteFile(source, []byte("---\nid: legacy\n---\nbody\n"), 0600))
	notebookBytes, err := os.ReadFile(source)
	require.NoError(t, err)
	notesSource := filepath.Join(notesDir, "notes.gob.gz")
	notesBytes, err := os.ReadFile(notesSource)
	require.NoError(t, err)
	scopeSource := filepath.Join(root, "scopes.json")
	require.NoError(t, os.WriteFile(scopeSource, []byte(`{"legacy":{"repos":["r"]}}`), 0600))
	t.Setenv("GORTEX_SCOPES_PATH", scopeSource)
	conf := config.Default()
	conf.Semantic.Enabled = false
	for round := range 2 {
		stack, err := NewSharedServer(SharedServerConfig{Lifecycle: LifecycleOneshot, BackendPath: filepath.Join(root, "graph.sqlite"), Config: conf, Logger: zap.NewNop(), Embedder: EmbedderRequest{FlagChanged: true, FlagEnabled: false}, SideStores: SideStores{NotesDir: cache, NotesRepo: repo, NotebookPath: repo, FeedbackDir: cache, FeedbackRepo: repo}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, stack.Close()) })
		require.Nil(t, stack.Authored)
		require.NotNil(t, stack.Graph)
		require.NotNil(t, stack.MCP)
		require.Zero(t, stack.Graph.Stats().TotalNodes)
		ctx := gortexmcp.WithSessionID(context.Background(), "embedded")
		require.NotNil(t, stack.MCP.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`)))
		stack.MCP.NoteSessionToolPolicy("embedded", "full", "hide")
		for _, tc := range []struct {
			name string
			args map[string]any
		}{{"query_notes", map[string]any{"session_id": "all"}}, {"store_memory", map[string]any{"body": "not saved"}}, {"notebook_used", map[string]any{"id": "legacy"}}, {"list_scopes", map[string]any{}}} {
			stack.MCP.EnsureToolPromoted(tc.name)
			raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": round + 2, "method": "tools/call", "params": map[string]any{"name": tc.name, "arguments": tc.args}})
			require.NoError(t, err)
			reply := stack.MCP.MCPServer().HandleMessage(ctx, raw)
			data, err := json.Marshal(reply)
			require.NoError(t, err)
			var envelope struct {
				Error  any                   `json:"error"`
				Result *mcpgo.CallToolResult `json:"result"`
			}
			require.NoError(t, json.Unmarshal(data, &envelope))
			require.Nil(t, envelope.Error)
			require.NotNil(t, envelope.Result)
			require.True(t, envelope.Result.IsError)
			require.Contains(t, string(data), "start it with")
		}
		stack.savingsOwner.AddObservation(savings.Observation{Tool: "graph", Saved: int64(round + 2)})
		require.NoError(t, stack.Close())
		for _, path := range []string{persistence.DefaultSidecarPath(cache), persistence.DefaultSidecarPath(filepath.Join(repo, ".gortex")), persistence.DefaultSidecarPath(platform.MemoriesDir()), persistence.DefaultSidecarPath(root)} {
			_, err := os.Stat(path)
			require.True(t, os.IsNotExist(err), path)
		}
		paths, err := persistence.ResolveAuthoredPaths(platform.DataDir())
		require.NoError(t, err)
		_, err = os.Stat(paths.DB)
		require.True(t, os.IsNotExist(err))
	}
	after, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, notebookBytes, after)
	after, err = os.ReadFile(notesSource)
	require.NoError(t, err)
	require.Equal(t, notesBytes, after)
	for _, source := range []string{source, notesSource, scopeSource} {
		_, err := os.Stat(source + ".bak")
		require.True(t, os.IsNotExist(err))
	}
	queue, err := persistence.ReadAccountingQueueStatus(platform.DataDir())
	require.NoError(t, err)
	require.GreaterOrEqual(t, queue.Pending, 2)
	override, err := persistence.ReadAccountingQueueStatus(cache)
	require.NoError(t, err)
	require.Zero(t, override.Pending)
}
