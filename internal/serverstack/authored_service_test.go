package serverstack

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/savings"
	"github.com/zzet/gortex/internal/testenv"
	"go.uber.org/zap"
)

func TestAuthoredOwnerStackKeepsGraphAvailableAndReopensOnNextCall(t *testing.T) {
	testenv.Sandbox(t)
	data := platform.DataDir()
	require.NoError(t, os.MkdirAll(data, 0o700))
	path := persistence.DefaultSidecarPath(data)
	require.NoError(t, os.WriteFile(path, []byte("corrupt SQLite fixture"), 0o600))
	legacy := filepath.Join(t.TempDir(), "savings.json")
	require.NoError(t, os.WriteFile(legacy, []byte("legacy source stays unchanged"), 0o600))
	conf := config.Default()
	conf.Semantic.Enabled = false
	stack, err := NewSharedServer(SharedServerConfig{
		Lifecycle: LifecycleDaemon, BackendPath: filepath.Join(t.TempDir(), "graph.sqlite"), Config: conf, Logger: zap.NewNop(),
		Embedder:   EmbedderRequest{FlagChanged: true, FlagEnabled: false},
		SideStores: SideStores{NotesDir: data, NotesRepo: "daemon", NotebookPath: t.TempDir()}, SavingsLegacyJSON: legacy,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stack.Close()) })
	require.NotNil(t, stack.Graph)
	require.NotNil(t, stack.MCP)
	require.NotNil(t, stack.Authored)
	require.Zero(t, stack.Graph.Stats().TotalNodes, "graph service remains usable")
	records := stack.Authored.Sidecar(path)
	require.Error(t, records.OpenError(), "startup open cause was lost")
	_, err = records.LoadNotesRows("repo")
	require.Error(t, err)
	require.Same(t, err, records.OpenError())
	require.NoError(t, os.Remove(path))
	require.NoError(t, records.UpsertNote("repo", persistence.NoteEntry{ID: "recovered", Body: "kept"}))
	require.Nil(t, records.OpenError())
	rows, err := records.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "recovered", rows[0].ID)
	contents, err := os.ReadFile(legacy)
	require.NoError(t, err)
	require.Equal(t, "legacy source stays unchanged", string(contents))
	paths, err := persistence.ResolveAuthoredPaths(data)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(paths.DB, "CURRENT"))
	require.True(t, os.IsNotExist(err), "ownership activated the future record engine")
	_, err = os.Stat(paths.DropNew)
	require.True(t, os.IsNotExist(err), "owner bridge created a drop queue")
	stack.addCleanup("authored-user", func() error { return records.UpsertNote("repo", persistence.NoteEntry{ID: "last"}) })
	// An earlier-registered producer joins later in LIFO order. Its last
	// accounting must reach the still-open ledger, not a closed borrower.
	stack.cleanup = append([]sharedCleanup{{name: "terminal-accounting", close: func() error {
		stack.savingsOwner.AddObservation(savings.Observation{Saved: 6, Returned: 2})
		return nil
	}}}, stack.cleanup...)
	require.NoError(t, stack.Close())
	_, err = records.LoadNotesRows("repo")
	require.ErrorIs(t, err, persistence.ErrAuthoredServiceClosed)
	reopened, err := persistence.OpenSidecar(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	rows, err = reopened.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Len(t, rows, 2, "service closed before its last user")
	events, err := reopened.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, events, 1, "ledger closed before its producer joined")
	require.EqualValues(t, 6, events[0].Saved)
}
