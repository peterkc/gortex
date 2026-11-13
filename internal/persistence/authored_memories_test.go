//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredMemoriesMatchSQLiteTwoPassTrimAndReopen(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	for _, row := range []MemoryEntry{
		{ID: "high-old", Timestamp: time.Unix(-1, 0), UpdatedAt: time.Unix(8, 1), LastAccessed: time.Unix(9, 1), AccessCount: 7, Body: "body", Title: "title", Kind: "decision", Source: "user", Confidence: 0.75, Importance: 5, AuthorAgent: "agent", SymbolIDs: []string{"x", "x"}, FilePaths: []string{"nested/../alias.go"}, AutoLinks: []string{"y", "y"}, Tags: []string{"Tag", "Tag"}, WorkspaceID: "w", ProjectID: "p", RepoPrefix: "r", SupersededBy: "next"},
		{ID: "low-new", Timestamp: time.Unix(7, 0), Importance: 2}, {ID: "pinned", Pinned: true, Importance: 1}, {ID: "a\x00nested", Importance: 4}, {ID: "b", Importance: 3},
	} {
		require.NoError(t, sqlite.UpsertMemory("repo", row))
		require.NoError(t, native.UpsertMemory("repo", row))
	}
	other := MemoryEntry{ID: "high-old", Body: "other"}
	require.NoError(t, sqlite.UpsertMemory("other", other))
	require.NoError(t, native.UpsertMemory("other", other))
	compare := func(repo string) {
		w, err := sqlite.LoadMemoriesRows(repo)
		require.NoError(t, err)
		g, err := native.LoadMemoriesRows(repo)
		require.NoError(t, err)
		require.Equal(t, w, g)
	}
	compare("repo")
	for _, cap := range []int{9, 4, 2, 0, -1} {
		require.NoError(t, sqlite.TrimMemories("repo", cap))
		require.NoError(t, native.TrimMemories("repo", cap))
		compare("repo")
		compare("other")
	}
	for range 2 {
		require.NoError(t, sqlite.DeleteMemory("repo", "pinned"))
		require.NoError(t, native.DeleteMemory("repo", "pinned"))
	}
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	row := MemoryEntry{ID: "pinned", Body: "re-added"}
	require.NoError(t, sqlite.UpsertMemory("repo", row))
	require.NoError(t, native.UpsertMemory("repo", row))
	compare("repo")
	compare("missing")
}

func TestAuthoredMemoriesConstructorAndClosedRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, err = s.LoadMemoriesRows("repo")
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.ErrorIs(t, s.UpsertMemory("repo", MemoryEntry{ID: "n"}), ErrAuthoredClosed)
	require.ErrorIs(t, s.DeleteMemory("repo", "n"), ErrAuthoredClosed)
	require.ErrorIs(t, s.TrimMemories("repo", 1), ErrAuthoredClosed)
}
