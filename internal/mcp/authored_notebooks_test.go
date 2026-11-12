//go:build darwin || linux

package mcp

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func TestAuthoredNotebookManagerReopenAndErrorPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	s, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	manager := &notebookManager{sidecar: s, repoKey: "repo", ttl: 30 * 24 * time.Hour}
	entry, err := manager.Save(notebookEntry{ID: "n", Title: "title", Body: "kept"})
	require.NoError(t, err)
	require.NoError(t, s.Close())
	s, err = persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	manager = &notebookManager{sidecar: s, repoKey: "repo"}
	got, ok := manager.Get("n")
	require.True(t, ok)
	require.Equal(t, entry, got)
	require.NoError(t, s.Close())
	require.Empty(t, manager.List())
	_, ok = manager.Get("n")
	require.False(t, ok)
	_, err = manager.Save(notebookEntry{ID: "refused"})
	require.ErrorIs(t, err, persistence.ErrAuthoredClosed)
	memory := &notebookManager{}
	_, err = memory.Save(notebookEntry{})
	require.EqualError(t, err, "notebook is not initialised")
	require.Empty(t, memory.List())
	require.NoError(t, memory.Delete("n"))
}
