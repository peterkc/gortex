//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthoredPrefixRewriteMatchesSQLiteColumnsAndOneShot(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	note := NoteEntry{ID: "n", SymbolID: "old", AutoLinks: []string{"old"}}
	memory := MemoryEntry{ID: "m", SymbolIDs: []string{"old", "old", "same", "missing", ""}, AutoLinks: []string{"old", "same"}, FilePaths: []string{"old"}}
	book := NotebookRow{ID: "b", SymbolIDs: []string{"old", "same"}}
	supp := SuppressionEntry{IdentityKey: "s", SymbolID: "old"}
	for _, repo := range []string{"repo", "other"} {
		require.NoError(t, sqlite.UpsertNote(repo, note))
		require.NoError(t, native.UpsertNote(repo, note))
		require.NoError(t, sqlite.UpsertMemory(repo, memory))
		require.NoError(t, sqlite.UpsertNotebook(repo, book))
		require.NoError(t, native.UpsertNotebook(repo, book))
		require.NoError(t, sqlite.UpsertSuppression(repo, supp))
		require.NoError(t, native.UpsertSuppression(repo, supp))
		require.NoError(t, native.Write([]AuthoredRecord{authoredTestRecord(t, AuthoredMemories, repo, "m", 1, memory)}))
	}
	var calls []string
	rewrite := func(id string) string {
		calls = append(calls, id)
		if id == "old" {
			return "repo::old"
		}
		if id == "same" {
			return id
		}
		return ""
	}
	want, err := sqlite.PrefixSymbolIDs("repo", rewrite)
	require.NoError(t, err)
	require.Equal(t, 5, want)
	wantCalls := calls
	calls = nil
	got, err := native.PrefixSymbolIDs("repo", rewrite)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, wantCalls, calls)
	for _, repo := range []string{"repo", "other"} {
		w, err := sqlite.LoadNotesRows(repo)
		require.NoError(t, err)
		g, err := native.LoadNotesRows(repo)
		require.NoError(t, err)
		require.Equal(t, w, g)
		bw, err := sqlite.LoadNotebookRows(repo)
		require.NoError(t, err)
		bg, err := native.LoadNotebookRows(repo)
		require.NoError(t, err)
		require.Equal(t, bw, bg)
		sw, err := sqlite.LoadSuppressions(repo)
		require.NoError(t, err)
		sg, err := native.LoadSuppressions(repo)
		require.NoError(t, err)
		require.Equal(t, sw, sg)
		mw, err := sqlite.LoadMemoriesRows(repo)
		require.NoError(t, err)
		_, records, err := native.Snapshot()
		require.NoError(t, err)
		var wire authoredMemoryEntry
		require.NoError(t, decodeAuthoredJSON(authoredPrior(records, AuthoredMemories, repo, "m").Data, &wire))
		require.Equal(t, mw, []MemoryEntry{MemoryEntry(wire)})
	}
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	calls = nil
	got, err = native.PrefixSymbolIDs("repo", rewrite)
	require.NoError(t, err)
	require.Zero(t, got)
	require.Empty(t, calls)
}

func TestAuthoredPrefixRewriteConstructorNilAndClosedRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	n, err := s.PrefixSymbolIDs("repo", func(id string) string { return "r::" + id })
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.Zero(t, n)
	n, err = s.PrefixSymbolIDs("", func(id string) string { return id })
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = s.PrefixSymbolIDs("repo", nil)
	require.NoError(t, err)
	require.Zero(t, n)
	var missing *AuthoredStore
	n, err = missing.PrefixSymbolIDs("repo", func(id string) string { return id })
	require.NoError(t, err)
	require.Zero(t, n)
}
