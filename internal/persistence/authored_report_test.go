package persistence

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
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
	dbBefore, err := os.ReadFile(DefaultSidecarPath(base))
	require.NoError(t, err)
	walBefore, err := os.ReadFile(DefaultSidecarPath(base) + "-wal")
	require.NoError(t, err)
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
	owner.open = func(path string) (*SidecarStore, error) { opened++; return open(path) }
	records := owner.Sidecar(DefaultSidecarPath(base))
	_, err = records.LoadNotesRows("repo")
	require.ErrorContains(t, err, "lock held by current process")
	require.Same(t, err, records.OpenError())
	require.Zero(t, opened, "native contention must refuse before SQL open")
	require.Error(t, owner.EnsureAvailable())
	require.Zero(t, opened)
	require.NoError(t, report.Close())
	dbAfter, err := os.ReadFile(DefaultSidecarPath(base))
	require.NoError(t, err)
	walAfter, err := os.ReadFile(DefaultSidecarPath(base) + "-wal")
	require.NoError(t, err)
	require.Equal(t, dbBefore, dbAfter)
	require.Equal(t, walBefore, walAfter)
	notes, err := records.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Nil(t, notes)
	require.Equal(t, 1, opened)
	require.NoError(t, owner.EnsureAvailable())
	require.Equal(t, 1, opened)
	_, err = OpenAuthoredReport(base)
	require.Error(t, err, "the daemon owns the same native directory")
	require.NoError(t, owner.Close())
	again, err := OpenAuthoredReport(base)
	require.NoError(t, err)
	require.NoError(t, again.Close())
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(paths.DB, "CURRENT"))
	require.True(t, os.IsNotExist(err), "ownership does not activate a Pebble authored DB")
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
			paths, err := ResolveAuthoredPaths(base)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(paths.DB, 0o700))
			path := DefaultSidecarPath(base)
			if kind == "corrupt" {
				require.NoError(t, os.WriteFile(path, []byte("corrupt DB"), 0o600))
			}
			if kind == "permission" {
				seedAuthoredReport(t, base)
				require.NoError(t, os.Chmod(path, 0))
				t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0o600)) })
			}
			_, err = OpenAuthoredReport(base)
			require.Error(t, err)
			lock, err := pebble.LockDirectory(paths.DB, vfs.Default)
			require.NoError(t, err, "failed read-only opens must release native ownership")
			require.NoError(t, lock.Close())
			if kind == "missing-data" {
				_, err = os.Stat(path)
				require.True(t, os.IsNotExist(err))
			}
			if kind == "corrupt" {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, "corrupt DB", string(data))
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

type reportCloseBarrier struct {
	entered, release chan struct{}
	cause            error
}

func (c *reportCloseBarrier) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unused prepare")
}
func (c *reportCloseBarrier) Begin() (driver.Tx, error)  { return nil, errors.New("unused begin") }
func (c *reportCloseBarrier) Ping(context.Context) error { return nil }
func (c *reportCloseBarrier) Close() error               { close(c.entered); <-c.release; return c.cause }

type reportCloseConnector struct{ conn *reportCloseBarrier }

func (c reportCloseConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }
func (c reportCloseConnector) Driver() driver.Driver                        { return reportCloseDriver{} }

type reportCloseDriver struct{}

func (reportCloseDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unused open") }

func TestAuthoredReportCloseRetainsNativeLockUntilDataCloseCompletes(t *testing.T) {
	base := t.TempDir()
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(paths.DB, 0o700))
	lock, err := pebble.LockDirectory(paths.DB, vfs.Default)
	require.NoError(t, err)
	cause := errors.New("data close cause")
	conn := &reportCloseBarrier{entered: make(chan struct{}), release: make(chan struct{}), cause: cause}
	db := sql.OpenDB(reportCloseConnector{conn: conn})
	require.NoError(t, db.Ping())
	report := &AuthoredReport{Paths: paths, Records: &SidecarStore{db: db}, lock: lock}
	closed := make(chan error, 1)
	go func() { closed <- report.Close() }()
	<-conn.entered
	other, heldErr := pebble.LockDirectory(paths.DB, vfs.Default)
	if heldErr == nil {
		require.NoError(t, other.Close())
	}
	close(conn.release)
	closeErr := <-closed
	require.Error(t, heldErr, "native lock released before data close finished")
	require.ErrorIs(t, closeErr, cause)
	other, err = pebble.LockDirectory(paths.DB, vfs.Default)
	require.NoError(t, err)
	require.NoError(t, other.Close())
	require.NoError(t, report.Close())
}
