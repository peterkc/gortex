package serverstack

import (
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/testenv"
	"go.uber.org/zap"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAuthoredReportHeldDuringRealStackStartupKeepsGraphAndRecovers(t *testing.T) {
	testenv.Sandbox(t)
	data := platform.DataDir()
	seed := persistence.NewAuthoredService(data)
	_, err := seed.Sidecar(persistence.DefaultSidecarPath(data)).CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.NoError(t, seed.Close())
	report, err := persistence.OpenAuthoredReport(data)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, report.Close()) })
	conf := config.Default()
	conf.Semantic.Enabled = false
	stack, err := NewSharedServer(SharedServerConfig{
		Lifecycle: LifecycleDaemon, BackendPath: filepath.Join(t.TempDir(), "graph.sqlite"), Config: conf, Logger: zap.NewNop(),
		Embedder:   EmbedderRequest{FlagChanged: true, FlagEnabled: false},
		SideStores: SideStores{NotesDir: data, NotesRepo: "daemon", NotebookPath: t.TempDir()},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stack.Close()) })
	require.Zero(t, stack.Graph.Stats().TotalNodes)
	records := stack.Authored.Sidecar(persistence.DefaultSidecarPath(data))
	require.ErrorIs(t, records.OpenError(), persistence.ErrAuthoredOwnerHeld)
	_, err = records.LoadNotesRows("repo")
	require.ErrorIs(t, err, persistence.ErrAuthoredOwnerHeld)
	require.Same(t, err, records.OpenError())
	require.NoError(t, report.Close())
	require.NoError(t, records.UpsertNote("repo", persistence.NoteEntry{ID: "after-report", Body: "kept"}))
	require.NoError(t, stack.Authored.EnsureAvailable())
	require.NoError(t, stack.Authored.EnsureAvailable())
	rows, err := records.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	paths, err := persistence.ResolveAuthoredPaths(data)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(paths.DB, "CURRENT"))
	require.True(t, os.IsNotExist(err))
}
