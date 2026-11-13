//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredNotebooksMatchSQLiteTTLAndReopen(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	for _, row := range []NotebookRow{
		{ID: "z", Title: "title", Body: "body", Tags: []string{"x", "x"}, SymbolIDs: []string{"a", "a"}, UsedCount: 9, Created: time.Unix(1, 1), Updated: time.Unix(5, 1), LastUsed: time.Unix(8, 1)},
		{ID: "a\x00nested", Tags: []string{}, Updated: time.Unix(5, 1)},
		{ID: "negative", Updated: time.Unix(7, 0), LastUsed: time.Unix(-1, 0)},
		{ID: "zero"},
	} {
		require.NoError(t, sqlite.UpsertNotebook("repo", row))
		require.NoError(t, native.UpsertNotebook("repo", row))
	}
	other := NotebookRow{ID: "zero", Body: "other repo"}
	require.NoError(t, sqlite.UpsertNotebook("other", other))
	require.NoError(t, native.UpsertNotebook("other", other))
	compare := func(repo string) {
		want, err := sqlite.LoadNotebookRows(repo)
		require.NoError(t, err)
		got, err := native.LoadNotebookRows(repo)
		require.NoError(t, err)
		require.Equal(t, want, got)
		for _, id := range []string{"z", "a\x00nested", "negative", "zero", "missing"} {
			w, wok := sqlite.GetNotebookRow(repo, id)
			g, gok := native.GetNotebookRow(repo, id)
			require.Equal(t, wok, gok)
			require.Equal(t, w, g)
		}
	}
	compare("repo")
	for _, cutoff := range []time.Time{{}, time.Unix(0, 0), time.Unix(6, 0), time.Unix(8, 1), time.Unix(9, 0)} {
		require.NoError(t, sqlite.NotebookPrune("repo", cutoff))
		require.NoError(t, native.NotebookPrune("repo", cutoff))
		compare("repo")
		compare("other")
	}
	for range 2 {
		require.NoError(t, sqlite.DeleteNotebook("repo", "missing"))
		require.NoError(t, native.DeleteNotebook("repo", "missing"))
	}
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	row := NotebookRow{ID: "z", Body: "re-added"}
	require.NoError(t, sqlite.UpsertNotebook("repo", row))
	require.NoError(t, native.UpsertNotebook("repo", row))
	compare("repo")
}

func TestAuthoredNotebooksConstructorAndClosedRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = s.LoadNotebookRows("repo")
	require.ErrorIs(t, err, ErrAuthoredClosed)
	_, ok := s.GetNotebookRow("repo", "n")
	require.False(t, ok)
	require.ErrorIs(t, s.UpsertNotebook("repo", NotebookRow{ID: "n"}), ErrAuthoredClosed)
	require.ErrorIs(t, s.DeleteNotebook("repo", "n"), ErrAuthoredClosed)
	require.ErrorIs(t, s.NotebookPrune("repo", time.Unix(1, 0)), ErrAuthoredClosed)
	require.NoError(t, s.NotebookPrune("repo", time.Time{}), "SQLite returns before accessing a closed DB for zero cutoff")
}
