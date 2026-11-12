//go:build darwin || linux

package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func TestAuthoredMemoryManagerReopenAndErrorPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	s, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	manager := newMemoryManagerFromRecords(s, "repo")
	_, err = manager.Save(persistence.MemoryEntry{ID: "m", Body: "kept", Tags: []string{"Tag", "tag"}, SymbolIDs: []string{"old"}})
	require.NoError(t, err)
	require.NoError(t, s.Close())
	s, err = persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	manager = newMemoryManagerFromRecords(s, "repo")
	entry, ok := manager.Get("m")
	require.True(t, ok)
	require.Equal(t, "kept", entry.Body)
	require.Equal(t, []string{"tag"}, entry.Tags)
	require.NoError(t, s.Close())
	manager = newMemoryManagerFromRecords(s, "repo")
	require.Zero(t, manager.Count())
	_, err = manager.Save(persistence.MemoryEntry{ID: "refused"})
	require.ErrorIs(t, err, persistence.ErrAuthoredClosed)
	require.Equal(t, 1, manager.Count())
	memory := newMemoryManagerFromRecords(nil, "repo")
	_, err = memory.Save(persistence.MemoryEntry{ID: "memory"})
	require.NoError(t, err)
	require.Equal(t, 1, memory.Count())
}
