package persistence

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAuthoredSelectionFreshIdentityBeforeUse(t *testing.T) {
	base := t.TempDir()
	owner := NewAuthoredService(base)
	require.NoError(t, owner.EnsureAvailable())
	defer owner.Close()
	paths, err := owner.AuthoredPaths()
	require.NoError(t, err)
	selected, err := readAuthoredSelection(paths)
	require.NoError(t, err)
	require.Equal(t, authoredSchema, selected.Format)
	require.NotEmpty(t, selected.FreshInitID)
	require.Equal(t, selected.SelectionID, selected.FreshInitID)
	require.NotNil(t, selected.Catalogs)
	require.Empty(t, selected.Catalogs)
	require.Empty(t, selected.MigrationID)
	require.Empty(t, selected.SourceDigest)
	require.NoError(t, checkAuthoredIdentity(owner.store.engine.db, selected))
	revision, rows, err := owner.store.Snapshot()
	require.NoError(t, err)
	require.Zero(t, revision)
	require.Empty(t, rows)
	_, err = os.Stat(DefaultSidecarPath(base))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestAuthoredSelectionRefusals(t *testing.T) {
	for _, kind := range []string{"malformed", "unknown-field", "unknown-format", "wrong-root", "wrong-path", "selection-id", "identity", "init-id", "catalogs-absent", "missing-db", "corrupt-db", "migration-catalog"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			seedAuthoredReport(t, base)
			paths, err := ResolveAuthoredPaths(base)
			require.NoError(t, err)
			selected, err := readAuthoredSelection(paths)
			require.NoError(t, err)
			expected := ErrAuthoredInvalid
			switch kind {
			case "unknown-format":
				selected.Format++
			case "wrong-root":
				selected.Authored.Root = filepath.Join(base, "other")
			case "wrong-path":
				selected.Authored.Path = filepath.Join(base, "other")
			case "selection-id":
				selected.SelectionID = uuid.NewString()
			case "identity":
				selected.Authored.Identity = uuid.NewString()
			case "init-id":
				selected.FreshInitID = uuid.NewString()
			case "catalogs-absent":
				selected.Catalogs = nil
			case "missing-db":
				require.NoError(t, os.Rename(paths.DB, paths.DB+"-retained"))
			case "corrupt-db":
				require.NoError(t, os.WriteFile(authoredManifestPath(t, paths.DB), []byte("corrupt DB"), 0o600))
			case "migration-catalog":
				selected.FreshInitID = ""
				selected.MigrationID = uuid.NewString()
				selected.SourceDigest = authoredDigest([]byte("fixture"))
				selected.Catalogs = []SelectedAuthoredDB{{Root: filepath.Join(base, "catalog-root"), Path: filepath.Join(base, "catalog-root", "db"), Identity: uuid.NewString()}}
				expected = ErrAuthoredMigratedSelectionUnsupported
			}
			raw, err := json.Marshal(selected)
			require.NoError(t, err)
			if kind == "malformed" {
				raw = []byte("{")
			}
			if kind == "unknown-field" {
				raw = append(raw[:len(raw)-1], []byte(`,"future":true}`)...)
			}
			require.NoError(t, os.WriteFile(paths.Selection, raw, 0o600))
			before := authoredReportFiles(t, base)
			owner := NewAuthoredService(base)
			_, ownerErr := owner.Sidecar(DefaultSidecarPath(base)).LoadNotesRows("repo")
			require.Error(t, ownerErr)
			require.NoError(t, owner.Close())
			report, reportErr := OpenAuthoredReport(base)
			require.Nil(t, report)
			require.Error(t, reportErr)
			if kind != "missing-db" && kind != "corrupt-db" {
				require.ErrorIs(t, ownerErr, expected)
				require.ErrorIs(t, reportErr, expected)
			}
			require.Equal(t, before, authoredReportFiles(t, base), "refusal modified selected bytes or created replacement data")
		})
	}
}

func TestAuthoredSelectionLegacyAndUnselectedCandidatesNeverImport(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		base := t.TempDir()
		path := DefaultSidecarPath(base)
		require.NoError(t, os.WriteFile(path, []byte("legacy SQLite evidence"), 0o600))
		owner := NewAuthoredService(base)
		_, err := owner.Sidecar(path).LoadNotesRows("repo")
		require.ErrorIs(t, err, ErrAuthoredMigrationRequired)
		require.ErrorContains(t, err, "storage migrate")
		require.NoError(t, owner.Close())
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "legacy SQLite evidence", string(raw))
		_, err = os.Stat(filepath.Join(base, "authored"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("candidate", func(t *testing.T) {
		base := t.TempDir()
		paths, err := ResolveAuthoredPaths(base)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(paths.DB, 0o700))
		evidence := filepath.Join(paths.DB, "candidate")
		require.NoError(t, os.WriteFile(evidence, []byte("keep"), 0o600))
		owner := NewAuthoredService(base)
		require.ErrorIs(t, owner.EnsureAvailable(), ErrAuthoredMissingCurrent)
		require.NoError(t, owner.Close())
		raw, err := os.ReadFile(evidence)
		require.NoError(t, err)
		require.Equal(t, "keep", string(raw))
		_, err = os.Stat(paths.Selection)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

// Follow the catalog adapter's native WAL errorfs/fatal/reopen fixture. The
// default Pebble logger exits on real asynchronous WAL write or sync failure.
func TestAuthoredNativeWALSyncFailure(t *testing.T) {
	if root := os.Getenv("GX_AUTHORED_ERROR_ROOT"); root != "" {
		var enabled atomic.Bool
		kind := os.Getenv("GX_AUTHORED_ERROR_KIND")
		fs := errorfs.Wrap(vfs.Default, errorfs.InjectorFunc(func(op errorfs.Op) error {
			write := kind == "write" && op.Kind == errorfs.OpFileWrite
			sync := kind == "sync" && (op.Kind == errorfs.OpFileSync || op.Kind == errorfs.OpFileSyncData || op.Kind == errorfs.OpFileSyncTo)
			if enabled.Load() && strings.HasSuffix(op.Path, ".log") && (write || sync) {
				return errorfs.ErrInjected
			}
			return nil
		}))
		dir := filepath.Join(root, "db")
		lock, err := pebble.LockDirectory(dir, fs)
		require.NoError(t, err)
		db, err := pebble.Open(dir, &pebble.Options{FS: fs, Lock: lock, DisableWAL: false, ErrorIfNotExists: true})
		require.NoError(t, err)
		engine := &authoredEngine{db: db, lock: lock, published: db.NewSnapshot()}
		store := &AuthoredStore{engine: engine, dir: root, root: true}
		enabled.Store(true)
		a := authoredTestRecord(t, AuthoredNotes, "repo", "a", 2, NoteEntry{ID: "a", Body: "new"})
		b := authoredTestRecord(t, AuthoredNotes, "repo", "b", 2, NoteEntry{ID: "b", Body: "new"})
		err = store.Write([]AuthoredRecord{a, b})
		t.Fatalf("default native fatal unexpectedly returned: %v", err)
	}
	for _, kind := range []string{"write", "sync"} {
		t.Run(kind, func(t *testing.T) {
			store := openAuthoredTestStore(t, filepath.Join(t.TempDir(), "authored"))
			a := authoredTestRecord(t, AuthoredNotes, "repo", "a", 1, NoteEntry{ID: "a", Body: "old"})
			b := authoredTestRecord(t, AuthoredNotes, "repo", "b", 1, NoteEntry{ID: "b", Body: "old"})
			require.NoError(t, store.Write([]AuthoredRecord{a, b}))
			require.NoError(t, store.Close())
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAuthoredNativeWALSyncFailure$")
			cmd.Env = append(os.Environ(), "GX_AUTHORED_ERROR_ROOT="+store.dir, "GX_AUTHORED_ERROR_KIND="+kind)
			output, err := cmd.CombinedOutput()
			var exited *exec.ExitError
			require.ErrorAs(t, err, &exited)
			require.Equal(t, 1, exited.ExitCode())
			require.True(t, bytes.Contains(output, []byte("fatal commit error")), string(output))
			require.True(t, bytes.Contains(output, []byte("injected error")), string(output))
			store = openAuthoredTestStore(t, store.dir)
			revision, rows, err := store.Snapshot()
			require.NoError(t, err)
			require.Len(t, rows, 2)
			var first, second authoredNoteEntry
			require.NoError(t, json.Unmarshal(rows[0].Data, &first))
			require.NoError(t, json.Unmarshal(rows[1].Data, &second))
			require.Contains(t, []string{"old", "new"}, first.Body)
			require.Equal(t, first.Body, second.Body, "native recovery exposed a partial linked batch")
			if first.Body == "old" {
				require.Equal(t, uint64(1), revision)
			} else {
				require.Equal(t, uint64(2), revision)
			}
		})
	}
}
