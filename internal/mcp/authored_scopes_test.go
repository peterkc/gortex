//go:build darwin || linux

package mcp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func TestAuthoredScopesManagerReopenAndErrorPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	s, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	st := newScopeStoreFromRecords(s)
	require.NoError(t, st.put(SavedScope{Name: "z", Repos: []string{"r"}, Paths: []string{"src"}}))
	require.NoError(t, st.put(SavedScope{Name: ""}))
	require.NoError(t, s.Close())
	s, err = persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	st = newScopeStoreFromRecords(s)
	require.Equal(t, []SavedScope{{Name: "z", Repos: []string{"r"}, Paths: []string{"src"}}}, st.list())
	require.NoError(t, s.Close())
	st = newScopeStoreFromRecords(s)
	require.Empty(t, st.list())
	require.ErrorIs(t, st.put(SavedScope{Name: "refused"}), persistence.ErrAuthoredClosed)
	_, ok := st.get("refused")
	require.True(t, ok)
	memory := newScopeStoreFromRecords(nil)
	require.NoError(t, memory.put(SavedScope{Name: "memory"}))
	ok, err = memory.remove("memory")
	require.NoError(t, err)
	require.True(t, ok)
}
