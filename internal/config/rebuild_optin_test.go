package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGlobalConfigReadsRebuildSearchOptIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("repos:\n  - path: /a\n    name: a\n    rebuild_full: true\n  - path: /b\n    name: b\n"), 0600))
	cfg, err := LoadGlobal(path)
	require.NoError(t, err)
	require.Len(t, cfg.Repos, 2)
	require.True(t, cfg.Repos[0].RebuildFull, "explicit rebuild_full must be loaded")
	require.False(t, cfg.Repos[1].RebuildFull, "omitted rebuild_full must remain disabled")
}
