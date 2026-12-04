package indexer

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"go.uber.org/zap"
)

func TestRebuildFallbackAuditFailedWorkerDoesNotFinish(t *testing.T) {
	lease := t.TempDir()
	in, owner, err := os.Pipe()
	require.NoError(t, err)
	defer in.Close()
	require.NoError(t, owner.Close())
	o := rebuildfallbackaudit.Start(nil)
	defer o.Stop()
	err = runRebuildBuildWorker(t.Context(), lease, in, io.Discard, zap.NewNop(), store_pebble.RebuildLinkOptions{})
	require.Error(t, err)
	require.False(t, o.Stop().Finished)
}
