//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredNotesMatchSQLiteTrimAndReopen(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	clock := time.Unix(10, 123).In(time.FixedZone("offset", 3600))
	for _, row := range []NoteEntry{
		{ID: "b", Timestamp: clock, UpdatedAt: clock, Body: "body", Tags: []string{"Tag", "Tag"}, AutoLinks: []string{"r::x", "r::x"}, SessionID: "s", ClientName: "c", FilePath: "src/../alias/nested.go", SymbolID: "r::x", RepoPrefix: "r", WorkspaceID: "w", ProjectID: "p"},
		{ID: "a\x00nested", Timestamp: clock, Pinned: true},
		{ID: "zero", Tags: []string{}},
		{ID: "negative", Timestamp: time.Unix(-1, 0)},
	} {
		require.NoError(t, sqlite.UpsertNote("repo", row))
		require.NoError(t, native.UpsertNote("repo", row))
	}
	require.NoError(t, sqlite.UpsertNote("other", NoteEntry{ID: "negative", Body: "other repo"}))
	require.NoError(t, native.UpsertNote("other", NoteEntry{ID: "negative", Body: "other repo"}))
	compare := func(repo string) {
		want, err := sqlite.LoadNotesRows(repo)
		require.NoError(t, err)
		got, err := native.LoadNotesRows(repo)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	compare("repo")
	for _, cap := range []int{9, 3, 1, 0, -1} {
		require.NoError(t, sqlite.TrimNotes("repo", cap))
		require.NoError(t, native.TrimNotes("repo", cap))
		compare("repo")
		compare("other")
	}
	require.NoError(t, sqlite.DeleteNote("repo", "a\x00nested"))
	require.NoError(t, native.DeleteNote("repo", "a\x00nested"))
	revision, _, err := native.Snapshot()
	require.NoError(t, err)
	require.NoError(t, sqlite.DeleteNote("repo", "a\x00nested"))
	require.NoError(t, native.DeleteNote("repo", "a\x00nested"))
	require.NoError(t, native.DeleteNote("repo", "missing"))
	after, _, err := native.Snapshot()
	require.NoError(t, err)
	require.Equal(t, revision, after, "missing/repeated deletes are no-ops")
	row := NoteEntry{ID: "a\x00nested", Body: "re-added", Timestamp: clock}
	require.NoError(t, sqlite.UpsertNote("repo", row))
	require.NoError(t, native.UpsertNote("repo", row))
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	compare("repo")
	compare("missing")
}

func TestAuthoredNotesConstructorFailureAndClosedRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = s.LoadNotesRows("repo")
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.ErrorIs(t, s.UpsertNote("repo", NoteEntry{ID: "n"}), ErrAuthoredClosed)
	require.ErrorIs(t, s.DeleteNote("repo", "n"), ErrAuthoredClosed)
	require.ErrorIs(t, s.TrimNotes("repo", 1), ErrAuthoredClosed)
	_, err = OpenAuthoredStore("")
	require.ErrorIs(t, err, ErrAuthoredInvalid)
}
