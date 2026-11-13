package persistence

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/zzet/gortex/internal/sqliteconn"
)

var ErrAuthoredOwnerHeld = errors.New("persistence: authored root is held")

// AuthoredReport holds the canonical native ownership lock and a private,
// physical read-only SQLite handle during the record-interface bridge. It never
// enters the legacy process cache or creates a missing store. The records step
// reuses this same Lock with Pebble Options.Lock, not a second authored lock.
type AuthoredReport struct {
	Paths   AuthoredPaths
	Records *SidecarStore
	lock    *pebble.Lock
}

func OpenAuthoredReport(dataDir string) (_ *AuthoredReport, err error) {
	paths, err := ResolveAuthoredPaths(dataDir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(paths.DB)
	if err != nil {
		return nil, fmt.Errorf("persistence: selected authored directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("persistence: selected authored directory %q is not a directory", paths.DB)
	}
	lock, err := acquireAuthoredLock(paths.DB)
	if err != nil {
		return nil, fmt.Errorf("persistence: acquire authored report ownership: %w", err)
	}
	report := &AuthoredReport{Paths: paths, lock: lock}
	defer func() {
		if err != nil {
			err = errors.Join(err, report.Close())
		}
	}()
	path, err := canonicalAuthoredPath(DefaultSidecarPath(paths.DataDir))
	if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	query := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(0)"}}
	uri.RawQuery = query.Encode()
	var db *sql.DB
	db, err = sqliteconn.Open(uri.String())
	if err != nil {
		return nil, fmt.Errorf("persistence: open read-only authored report: %w", err)
	}
	db.SetMaxOpenConns(1)
	report.Records = &SidecarStore{db: db}
	// Force the physical open while the native lock is held. This checks the
	// committed DB header, without schema creation, migration or an import.
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return nil, fmt.Errorf("persistence: read-only authored report: %w", err)
	}
	return report, nil
}

func (r *AuthoredReport) Close() error {
	var errs []error
	if r.Records != nil {
		errs = append(errs, r.Records.Close())
		r.Records = nil
	}
	if r.lock != nil {
		errs = append(errs, r.lock.Close())
		r.lock = nil
	}
	return errors.Join(errs...)
}

// acquireOwnership is called only while opening a binding. Ordinary record
// calls retain their existing admission lock and never touch the filesystem.
func (s *AuthoredService) acquireOwnership() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrAuthoredServiceClosed
	}
	if s.lock != nil {
		return nil
	}
	if s.dataDir == "" {
		return errors.New("persistence: authored data directory is empty")
	}
	paths, err := ResolveAuthoredPaths(s.dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(paths.DB, 0o700); err != nil {
		return fmt.Errorf("persistence: authored ownership directory: %w", err)
	}
	lock, err := acquireAuthoredLock(paths.DB)
	if err != nil {
		return fmt.Errorf("persistence: acquire authored ownership: %w", err)
	}
	s.paths, s.lock = paths, lock
	return nil
}

// AuthoredPaths snapshots the physical root captured with native ownership.
// An untried service resolves its configuration without creating/opening it.
func (s *AuthoredService) AuthoredPaths() (AuthoredPaths, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return AuthoredPaths{}, ErrAuthoredServiceClosed
	}
	if s.lock != nil {
		return s.paths, nil
	}
	if s.dataDir == "" {
		return AuthoredPaths{}, errors.New("persistence: authored data directory is empty")
	}
	return ResolveAuthoredPaths(s.dataDir)
}

func acquireAuthoredLock(dir string) (*pebble.Lock, error) {
	lock, err := pebble.LockDirectory(dir, vfs.Default)
	if err != nil && nativeAuthoredLockHeld(err) {
		return nil, fmt.Errorf("%w: %w", ErrAuthoredOwnerHeld, err)
	}
	return lock, err
}
