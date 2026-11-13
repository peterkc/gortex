package persistence

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"
)

func seedAuthoredReport(t *testing.T, base string) {
	t.Helper()
	owner := NewAuthoredService(base)
	records := owner.Sidecar(DefaultSidecarPath(base))
	require.NoError(t, records.ApplyAccounting(AccountingBatch{
		Savings: []SavingsEvent{{TS: time.Unix(100, 0), Tool: "read", Repo: "repo", Language: "go", Saved: 7, Returned: 3}},
		CLI:     []CLIEvent{{TS: time.Unix(100, 0), SessionID: "session", Verb: "query"}},
	}))
	require.NoError(t, owner.Close())
}

func TestAuthoredReportNativeReadOnlyOwnershipAndOneReopen(t *testing.T) {
	base := t.TempDir()
	seedAuthoredReport(t, base)
	dbBefore := authoredReportFiles(t, base)
	report, err := OpenAuthoredReport(base)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, report.Close()) })
	rows, err := report.Records.CLIEventsBySession("session")
	require.NoError(t, err)
	require.Equal(t, []CLIEvent{{TS: time.Unix(100, 0).UTC(), SessionID: "session", Verb: "query"}}, rows)
	require.Error(t, report.Records.UpsertNote("repo", NoteEntry{ID: "must-not-write"}))
	owner := NewAuthoredService(base)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	opened := 0
	open := owner.open
	owner.open = func(path string) (*AuthoredStore, error) { opened++; return open(path) }
	records := owner.Sidecar(DefaultSidecarPath(base))
	_, err = records.LoadNotesRows("repo")
	require.ErrorContains(t, err, "lock held by current process")
	require.Same(t, err, records.OpenError())
	require.Equal(t, 1, opened, "one native ownership attempt")
	require.Error(t, owner.EnsureAvailable())
	require.Equal(t, 2, opened)
	require.NoError(t, report.Close())
	dbAfter := authoredReportFiles(t, base)
	require.Equal(t, dbBefore, dbAfter, "ReadOnly open/report/close changed selected files")
	notes, err := records.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Nil(t, notes)
	require.Equal(t, 3, opened)
	require.NoError(t, owner.EnsureAvailable())
	require.Equal(t, 3, opened)
	_, err = OpenAuthoredReport(base)
	require.Error(t, err, "the daemon owns the same native directory")
	require.NoError(t, owner.Close())
	again, err := OpenAuthoredReport(base)
	require.NoError(t, err)
	require.NoError(t, again.Close())
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	desc, err := pebble.Peek(paths.DB, vfs.Default)
	require.NoError(t, err)
	require.True(t, desc.Exists, "fresh owner selected its authored Pebble DB before use")
}

func TestAuthoredReportMissingCorruptAndPermissionNeverCreate(t *testing.T) {
	t.Run("missing-directory", func(t *testing.T) {
		base := t.TempDir()
		_, err := OpenAuthoredReport(base)
		require.ErrorIs(t, err, os.ErrNotExist)
		entries, err := os.ReadDir(base)
		require.NoError(t, err)
		require.Empty(t, entries)
	})
	for _, kind := range []string{"missing-data", "corrupt", "permission"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "permission" && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("fixture needs Unix file permissions for a non-root user")
			}
			base := t.TempDir()
			seedAuthoredReport(t, base)
			paths, err := ResolveAuthoredPaths(base)
			require.NoError(t, err)
			path := authoredManifestPath(t, paths.DB)
			switch kind {
			case "missing-data":
				require.NoError(t, os.Rename(paths.DB, paths.DB+"-retained"))
			case "corrupt":
				require.NoError(t, os.WriteFile(path, []byte("corrupt DB"), 0o600))
			case "permission":
				require.NoError(t, os.Chmod(path, 0))
				t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0o600)) })
			}
			_, err = OpenAuthoredReport(base)
			require.Error(t, err)
			if kind != "missing-data" {
				lock, err := pebble.LockDirectory(paths.DB, vfs.Default)
				require.NoError(t, err, "failed read-only opens must release native ownership")
				require.NoError(t, lock.Close())
			} else {
				_, err = os.Stat(paths.DB)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			if kind == "corrupt" {
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, "corrupt DB", string(raw))
			}
		})
	}
}

func TestAuthoredReportCanonicalAliasesShareNativeOwnership(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	require.NoError(t, os.Mkdir(real, 0o700))
	seedAuthoredReport(t, real)
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	first, err := OpenAuthoredReport(real)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	_, err = OpenAuthoredReport(alias)
	require.Error(t, err)
	require.NoError(t, first.Close())
	second, err := OpenAuthoredReport(alias)
	require.NoError(t, err)
	require.Equal(t, first.Paths, second.Paths)
	require.NoError(t, second.Close())
}

func TestAuthoredReportCloseRetainsNativeLockUntilDataCloseCompletes(t *testing.T) {
	base := t.TempDir()
	seedAuthoredReport(t, base)
	report, err := OpenAuthoredReport(base)
	require.NoError(t, err)
	cause := errors.New("data close cause")
	entered, release := make(chan struct{}), make(chan struct{})
	report.store.engine.fault = func(point string) error {
		if point == "before_close" {
			close(entered)
			<-release
			return cause
		}
		return nil
	}
	closed := make(chan error, 1)
	go func() { closed <- report.Close() }()
	<-entered
	other, heldErr := pebble.LockDirectory(report.Paths.DB, vfs.Default)
	if heldErr == nil {
		require.NoError(t, other.Close())
	}
	close(release)
	closeErr := <-closed
	require.Error(t, heldErr, "native lock released before data close finished")
	require.ErrorIs(t, closeErr, cause)
	other, err = pebble.LockDirectory(report.Paths.DB, vfs.Default)
	require.NoError(t, err)
	require.NoError(t, other.Close())
	require.NoError(t, report.Close())
}

func authoredReportFiles(t *testing.T, base string) map[string][32]byte {
	t.Helper()
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	out := map[string][32]byte{}
	require.NoError(t, filepath.WalkDir(paths.Root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[path] = sha256.Sum256(raw)
		}
		return nil
	}))
	return out
}

func authoredManifestPath(t *testing.T, dir string) string {
	t.Helper()
	desc, err := pebble.Peek(dir, vfs.Default)
	require.NoError(t, err)
	require.True(t, desc.Exists)
	require.NotEmpty(t, desc.ManifestFilename)
	return desc.ManifestFilename
}
