//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthoredScopesMatchSQLiteAndReopen(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(dir, "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	for _, row := range []ScopeRow{{Name: "z", Description: "all fields", Repos: []string{"r", "r"}, Paths: []string{"src/nested", "../alias", "src/nested"}}, {Name: ""}, {Name: "a\x00nested", Repos: []string{}}, {Name: "z", Description: "replaced", Repos: []string{"x"}, Paths: []string{"p"}}} {
		require.NoError(t, sqlite.UpsertScope(row))
		require.NoError(t, native.UpsertScope(row))
	}
	compare := func() {
		want, err := sqlite.LoadScopes()
		require.NoError(t, err)
		got, err := native.LoadScopes()
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, sqlite.ScopeCount(), native.ScopeCount())
	}
	compare()
	for _, name := range []string{"z", "z", "missing"} {
		require.NoError(t, sqlite.DeleteScope(name))
		require.NoError(t, native.DeleteScope(name))
	}
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	compare()
	row := ScopeRow{Name: "z", Description: "re-added"}
	require.NoError(t, sqlite.UpsertScope(row))
	require.NoError(t, native.UpsertScope(row))
	compare()
}

func TestAuthoredScopesConstructorAndClosedRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = s.LoadScopes()
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.ErrorIs(t, s.UpsertScope(ScopeRow{Name: "n"}), ErrAuthoredClosed)
	require.ErrorIs(t, s.DeleteScope("n"), ErrAuthoredClosed)
	require.Zero(t, s.ScopeCount())
}
