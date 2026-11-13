package serverstack

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/savings"
	"github.com/zzet/gortex/internal/testenv"
	"go.uber.org/zap"
)

func TestAuthoredDropSharedOneshotPublishesAfterLastProducer(t *testing.T) {
	testenv.Sandbox(t)
	root := t.TempDir()
	conf := config.Default()
	conf.Semantic.Enabled = false
	override := filepath.Join(root, "cache-override")
	stack, err := NewSharedServer(SharedServerConfig{
		Lifecycle: LifecycleOneshot, BackendPath: filepath.Join(root, "graph.sqlite"),
		Config: conf, Logger: zap.NewNop(), Embedder: EmbedderRequest{FlagChanged: true, FlagEnabled: false},
		SideStores: SideStores{NotesDir: override, NotesRepo: "r"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stack.Close()) })
	require.Nil(t, stack.Authored)
	require.NotNil(t, stack.savingsOwner)
	stack.savingsOwner.AddObservation(savings.Observation{Tool: "first", Saved: 2})
	stack.addCleanup("last-accounting", func() error {
		stack.savingsOwner.AddObservation(savings.Observation{Tool: "last", Saved: 3})
		return nil
	})
	require.NoError(t, stack.Close())
	pending, err := persistence.ReadAccountingQueueStatus(platform.DataDir())
	require.NoError(t, err)
	require.Equal(t, 1, pending.Pending)
	other, err := persistence.ReadAccountingQueueStatus(override)
	require.NoError(t, err)
	require.Zero(t, other.Pending)
	_, err = os.Stat(savings.DefaultDBPath())
	require.True(t, os.IsNotExist(err), "non-daemon accounting opened its SQL ledger")
}
