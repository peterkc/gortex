//go:build darwin || linux

package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func TestAuthoredNotesManagerReopenAndErrorPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	s, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	manager := newNotesManagerFromRecords(s, "repo")
	_, err = manager.Save(persistence.NoteEntry{ID: "n", Body: "kept", Tags: []string{"Tag", "tag"}})
	require.NoError(t, err)
	require.NoError(t, s.Close())
	s, err = persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	manager = newNotesManagerFromRecords(s, "repo")
	entry, ok := manager.Get("n")
	require.True(t, ok)
	require.Equal(t, "kept", entry.Body)
	require.Equal(t, []string{"tag"}, entry.Tags)
	require.NoError(t, s.Close())
	manager = newNotesManagerFromRecords(s, "repo")
	require.Zero(t, manager.Count(), "load failure keeps the existing empty-manager policy")
	_, err = manager.Save(persistence.NoteEntry{ID: "refused"})
	require.ErrorIs(t, err, persistence.ErrAuthoredClosed)
	require.Equal(t, 1, manager.Count(), "existing mutation-error policy keeps the in-memory edit")
	inMemory := newNotesManagerFromRecords(nil, "repo")
	_, err = inMemory.Save(persistence.NoteEntry{ID: "memory"})
	require.NoError(t, err)
	require.Equal(t, 1, inMemory.Count())
}
