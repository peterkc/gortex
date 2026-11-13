package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/testenv"
)

func TestCentralNotebookRequestRootsAliasesAndGraphLifecycle(t *testing.T) {
	testenv.Sandbox(t)
	srv, repoA, repoB := newIsolationServer(t)
	synthetic := filepath.Join(t.TempDir(), "notebook-cache")
	require.NoError(t, srv.InitNotebook(synthetic))
	paths, err := srv.authoredOwner.AuthoredPaths()
	require.NoError(t, err)
	records := srv.authoredOwner.Sidecar(persistence.DefaultSidecarPath(paths.DataDir))
	at := time.Now().UTC().Truncate(time.Millisecond)
	rows := map[string]persistence.NotebookRow{}
	for _, root := range []string{repoA, repoB} {
		row := persistence.NotebookRow{ID: "same", Title: filepath.Base(root), Body: "related [same](same.md)\n" + root, Tags: []string{"tag", "other"}, SymbolIDs: []string{"repo::symbol"}, UsedCount: 7, Created: at.Add(-time.Hour), Updated: at, LastUsed: at}
		key := persistence.RepoCacheKey(pathkey.CanonicalPath(root))
		require.NoError(t, records.UpsertNotebook(key, row))
		rows[key] = row
	}
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(repoA, alias))
	nested := filepath.Join(repoA, "nested")
	require.NoError(t, os.Mkdir(nested, 0700))
	for _, root := range []string{repoA, repoB, alias, nested} {
		ctx := sessionCtx(root, root)
		srv.NoteSessionToolPolicy(root, "full", "hide")
		call := facadeFrameCaller(t, srv, ctx)
		key := persistence.RepoCacheKey(pathkey.CanonicalPath(root))
		if root == nested {
			key = persistence.RepoCacheKey(pathkey.CanonicalPath(repoA))
		}
		require.False(t, call(1, "notebook_list", map[string]any{}).IsError)
		require.False(t, call(2, "notebook_find", map[string]any{"query": filepath.Base(rows[key].Title)}).IsError)
		shown := call(3, "notebook_show", map[string]any{"id": "same"})
		require.False(t, shown.IsError)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(toolResultText(shown)), &payload))
		require.Equal(t, rows[key].Title, payload["title"])
		require.Equal(t, rows[key].Body, payload["body"])
		require.False(t, call(4, "notebook_save", map[string]any{"id": "same", "title": rows[key].Title}).IsError)
		require.False(t, call(5, "notebook_used", map[string]any{"id": "same"}).IsError)
		got, ok := records.GetNotebookRow(key, "same")
		require.True(t, ok)
		require.Equal(t, rows[key].Body, got.Body)
		require.Equal(t, rows[key].Tags, got.Tags)
		require.Equal(t, rows[key].SymbolIDs, got.SymbolIDs)
		require.Equal(t, rows[key].Created, got.Created)
		require.Equal(t, rows[key].UsedCount+1, got.UsedCount)
		require.False(t, got.LastUsed.IsZero())
		require.False(t, got.Updated.IsZero())
		rows[key] = got
	}
	ctxA := sessionCtx("parallel", repoA)
	selected, err := srv.notebookFor(ctxA)
	require.NoError(t, err)
	before, ok := selected.Get("same")
	require.True(t, ok)
	var wg sync.WaitGroup
	errors := make(chan error, 12)
	for range 12 {
		wg.Go(func() { _, err := selected.MarkUsed("same"); errors <- err })
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	after, ok := selected.Get("same")
	require.True(t, ok)
	require.Equal(t, before.UsedCount+12, after.UsedCount)
	require.Equal(t, before.SymbolIDs, after.SymbolIDs)
	// Full graph eviction and re-registration do not own notebook records.
	prefix := srv.multiIndexer.RepoForFile(repoA)
	srv.NoteSessionToolPolicy("removed", "full", "hide")
	srv.NoteSessionToolPolicy("readded", "full", "hide")
	srv.multiIndexer.UntrackRepo(prefix)
	require.Nil(t, srv.multiIndexer.GetMetadata(prefix))
	require.False(t, facadeFrameCaller(t, srv, sessionCtx("removed", repoA))(6, "notebook_show", map[string]any{"id": "same"}).IsError)
	_, err = srv.multiIndexer.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoA, Name: "repo-a"})
	require.NoError(t, err)
	require.False(t, facadeFrameCaller(t, srv, sessionCtx("readded", repoA))(7, "notebook_show", map[string]any{"id": "same"}).IsError)
	retained, ok := records.GetNotebookRow(persistence.RepoCacheKey(pathkey.CanonicalPath(repoA)), "same")
	require.True(t, ok)
	require.Equal(t, entryToRow(after), retained)
	require.NoError(t, srv.authoredOwner.Close())
	owner := persistence.NewAuthoredService(paths.DataDir)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	require.NoError(t, srv.InitAuthored(owner, paths.DataDir, repoA, synthetic))
	reopened, err := srv.notebookFor(sessionCtx("restarted", alias))
	require.NoError(t, err)
	got, ok := reopened.Get("same")
	require.True(t, ok)
	require.Equal(t, after, got)
	for _, root := range []string{repoA, repoB, synthetic} {
		_, err := os.Stat(persistence.DefaultSidecarPath(filepath.Join(root, ".gortex")))
		require.True(t, os.IsNotExist(err), root)
	}
	syntheticRows, err := owner.Sidecar(persistence.DefaultSidecarPath(paths.DataDir)).LoadNotebookRows(persistence.RepoCacheKey(synthetic))
	require.NoError(t, err)
	require.Empty(t, syntheticRows)
}

func TestCentralNotebookExplicitLegacyRootsNoStartupImportOrSourceMutation(t *testing.T) {
	testenv.Sandbox(t)
	roots := []string{t.TempDir(), t.TempDir()}
	at := time.Now().UTC().Truncate(time.Millisecond)
	sources := map[string][]byte{}
	expected := map[string]persistence.NotebookRow{}
	for _, root := range roots {
		entry := notebookEntry{ID: "same", Title: root, Body: "[same](same.md) and [[related]]\n", Tags: []string{"one", "two"}, SymbolIDs: []string{"repo::A", "repo::B"}, UsedCount: 42, Created: at.Add(-time.Hour), Updated: at, LastUsed: at}
		source := filepath.Join(root, ".gortex", "notebook", "same.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(source), 0700))
		data := []byte(notebookMarshal(entry))
		require.NoError(t, os.WriteFile(source, data, 0600))
		sources[source] = data
		expected[persistence.RepoCacheKey(pathkey.CanonicalPath(root))] = entryToRow(entry)
	}
	srv := &Server{}
	attachTestAuthoredOwner(t, srv)
	require.NoError(t, srv.InitNotebook(roots[0]))
	require.Empty(t, srv.notebook.List(), "construction must not import Markdown")
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(roots[0], alias))
	explicit := []string{roots[1], alias, roots[0], roots[1]}
	imported, err := ReadLegacyNotebookRecords(explicit, nil)
	require.NoError(t, err)
	require.Len(t, imported, 2, "no tracked list is needed; aliases and repeats deduplicate")
	replay, err := ReadLegacyNotebookRecords(explicit, imported)
	require.NoError(t, err)
	require.Equal(t, imported, replay)
	paths, err := srv.authoredOwner.AuthoredPaths()
	require.NoError(t, err)
	records := srv.authoredOwner.Sidecar(persistence.DefaultSidecarPath(paths.DataDir))
	for _, record := range imported {
		require.Equal(t, uint64(1), record.Revision)
		require.False(t, record.Tombstone)
		require.Equal(t, persistence.AuthoredNotebooks, record.Kind)
		var wire map[string]any
		require.NoError(t, json.Unmarshal(record.Data, &wire))
		row := expected[record.RepoKey]
		require.Equal(t, row.ID, wire["id"])
		require.Equal(t, row.Title, wire["title"])
		require.Equal(t, row.Body, wire["body"])
		require.Equal(t, []any{"one", "two"}, wire["tags"])
		require.Equal(t, []any{"repo::A", "repo::B"}, wire["symbol_ids"])
		require.Equal(t, float64(42), wire["used_count"])
		require.Equal(t, row.Created.Format(time.RFC3339Nano), wire["created"])
		require.Equal(t, row.Updated.Format(time.RFC3339Nano), wire["updated"])
		require.Equal(t, row.LastUsed.Format(time.RFC3339Nano), wire["last_used"])
		// Fixture import only. Runtime construction does not call this adapter.
		require.NoError(t, records.UpsertNotebook(record.RepoKey, row))
		got, ok := records.GetNotebookRow(record.RepoKey, row.ID)
		require.True(t, ok)
		require.Equal(t, row, got)
	}
	for _, variant := range []string{"revision", "content", "tombstone"} {
		conflict := append([]persistence.AuthoredRecord(nil), imported...)
		switch variant {
		case "revision":
			conflict[0].Revision++
		case "content":
			var wire map[string]any
			require.NoError(t, json.Unmarshal(conflict[0].Data, &wire))
			wire["body"] = "different"
			conflict[0].Data, err = json.Marshal(wire)
			require.NoError(t, err)
		case "tombstone":
			conflict[0].Tombstone, conflict[0].Data = true, nil
		}
		result, err := ReadLegacyNotebookRecords(explicit, conflict)
		require.ErrorIs(t, err, persistence.ErrAuthoredConflict, variant)
		require.Nil(t, result)
	}
	for source, before := range sources {
		data, err := os.ReadFile(source)
		require.NoError(t, err)
		require.Equal(t, before, data)
		_, err = os.Stat(source + ".bak")
		require.True(t, os.IsNotExist(err))
		_, err = os.Stat(filepath.Join(filepath.Dir(filepath.Dir(source)), "sidecar.sqlite"))
		require.True(t, os.IsNotExist(err))
	}
}

func TestCentralNotebookRejectsAmbiguousMissingAndOwnerlessRequests(t *testing.T) {
	testenv.Sandbox(t)
	srv, repoA, _ := newIsolationServer(t)
	require.NoError(t, srv.InitNotebook(filepath.Join(t.TempDir(), "notebook-cache")))
	for _, ctx := range []context.Context{context.Background(), sessionCtx("relative", "relative/path"), sessionCtx("parent", filepath.Dir(filepath.Dir(repoA)))} {
		_, err := srv.notebookFor(ctx)
		require.Error(t, err)
	}
	// An explicitly supplied untracked root does not need a tracked graph.
	standalone := &Server{}
	attachTestAuthoredOwner(t, standalone)
	require.NoError(t, standalone.InitNotebook(""))
	selected, err := standalone.notebookFor(sessionCtx("explicit", repoA))
	require.NoError(t, err)
	_, err = selected.Save(notebookEntry{ID: "standalone", Body: "central"})
	require.NoError(t, err)
	_, err = standalone.notebookFor(context.Background())
	require.ErrorContains(t, err, "not initialised")
	require.NoError(t, srv.authoredOwner.Close())
	_, err = srv.notebookFor(sessionCtx("closed", repoA))
	require.ErrorIs(t, err, persistence.ErrAuthoredServiceClosed)
	srv.authoredOwner = nil
	_, err = srv.notebookFor(sessionCtx("ownerless", repoA))
	require.ErrorIs(t, err, ErrAuthoredRequiresDaemon)
}

func TestCentralNotebookMigrationRefusesUnmappedMalformedAndSymlinkSources(t *testing.T) {
	for _, contents := range []string{"---\nunknown: data\n---\nbody", "---\ncreated: invalid\n---\nbody", "---\nused_count: -1\n---\nbody", "---\nid: another\n---\nbody"} {
		t.Run(contents, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, ".gortex", "notebook", "one.md")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
			require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
			result, err := ReadLegacyNotebookRecords([]string{root}, nil)
			require.Error(t, err)
			require.Nil(t, result)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, contents, string(after))
		})
	}
	root := t.TempDir()
	dir := filepath.Join(root, ".gortex", "notebook")
	require.NoError(t, os.MkdirAll(dir, 0700))
	outside := filepath.Join(t.TempDir(), "outside.md")
	require.NoError(t, os.WriteFile(outside, []byte("outside"), 0600))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "link.md")))
	result, err := ReadLegacyNotebookRecords([]string{root}, nil)
	require.ErrorIs(t, err, persistence.ErrAuthoredInvalid)
	require.Nil(t, result)
	result, err = ReadLegacyNotebookRecords([]string{""}, nil)
	require.ErrorIs(t, err, persistence.ErrAuthoredInvalid)
	require.Nil(t, result)
	result, err = ReadLegacyNotebookRecords([]string{filepath.Join(t.TempDir(), "missing")}, nil)
	require.Error(t, err)
	require.Nil(t, result)
}
