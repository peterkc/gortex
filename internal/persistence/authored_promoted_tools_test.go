//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredPromotionsMatchSQLiteEpochsAndReopen(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	for _, row := range []PromotedToolEntry{{Tool: "z", WorkspaceID: "w", PromotedEpoch: 1, LastUsedEpoch: 3, UseCount: 4, UpdatedAt: time.Unix(1, 1)}, {Tool: "a\x00nested"}, {Tool: "z", WorkspaceID: "replaced", UseCount: 9}} {
		require.NoError(t, sqlite.UpsertPromotedTool("repo", row))
		require.NoError(t, native.UpsertPromotedTool("repo", row))
	}
	other := PromotedToolEntry{Tool: "z", WorkspaceID: "other"}
	require.NoError(t, sqlite.UpsertPromotedTool("other", other))
	require.NoError(t, native.UpsertPromotedTool("other", other))
	compare := func(repo string) {
		want, err := sqlite.LoadPromotedTools(repo)
		require.NoError(t, err)
		got, err := native.LoadPromotedTools(repo)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	compare("repo")
	compare("other")
	for _, repo := range []string{"repo", "repo", "other", "repo"} {
		w, err := sqlite.BumpSessionEpoch(repo)
		require.NoError(t, err)
		g, err := native.BumpSessionEpoch(repo)
		require.NoError(t, err)
		require.Equal(t, w, g)
	}
	for range 2 {
		require.NoError(t, sqlite.DeletePromotedTool("repo", "z"))
		require.NoError(t, native.DeletePromotedTool("repo", "z"))
	}
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	compare("repo")
	compare("other")
	row := PromotedToolEntry{Tool: "z", UseCount: 1}
	require.NoError(t, sqlite.UpsertPromotedTool("repo", row))
	require.NoError(t, native.UpsertPromotedTool("repo", row))
	compare("repo")
	w, err := sqlite.BumpSessionEpoch("repo")
	require.NoError(t, err)
	g, err := native.BumpSessionEpoch("repo")
	require.NoError(t, err)
	require.Equal(t, w, g)
}

func TestAuthoredPromotionsConstructorAndClosedRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = s.LoadPromotedTools("repo")
	require.ErrorIs(t, err, ErrAuthoredClosed)
	_, err = s.BumpSessionEpoch("repo")
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.ErrorIs(t, s.UpsertPromotedTool("repo", PromotedToolEntry{Tool: "n"}), ErrAuthoredClosed)
	require.ErrorIs(t, s.DeletePromotedTool("repo", "n"), ErrAuthoredClosed)
}
