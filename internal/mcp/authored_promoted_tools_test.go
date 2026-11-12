//go:build darwin || linux

package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func TestAuthoredPromotionManagerReopenDemotionAndErrorPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	s, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	manager := &promotedToolsManager{sidecar: s, repoKey: "repo", live: map[string]persistence.PromotedToolEntry{}}
	require.Empty(t, manager.Load())
	manager.Record("tool", "workspace")
	manager.Record("tool", "")
	require.True(t, manager.Has("tool"))
	require.NoError(t, s.Close())
	s, err = persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	manager = &promotedToolsManager{sidecar: s, repoKey: "repo", live: map[string]persistence.PromotedToolEntry{}}
	require.Equal(t, []string{"tool"}, manager.Load())
	rows, err := s.LoadPromotedTools("repo")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, int64(2), rows[0].UseCount)
	require.Equal(t, "workspace", rows[0].WorkspaceID)
	require.Equal(t, []string{"tool"}, manager.Load())
	require.Empty(t, manager.Load())
	rows, err = s.LoadPromotedTools("repo")
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, s.Close())
	require.Empty(t, manager.Load())
	manager.Record("refused", "w")
	require.True(t, manager.Has("refused"), "existing error policy keeps the in-memory edit")
	memory := &promotedToolsManager{live: map[string]persistence.PromotedToolEntry{}}
	require.Empty(t, memory.Load())
	memory.Record("ignored", "")
	require.Empty(t, memory.Names())
}
