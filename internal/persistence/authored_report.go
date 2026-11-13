package persistence

import (
	"errors"
	"fmt"
	"os"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
)

var ErrAuthoredOwnerHeld = errors.New("persistence: authored root is held")

// AuthoredReport holds the same native ownership lock and a private ReadOnly
// selected DB. Reports never create, import, reset or enter the writer cache.
type AuthoredReport struct {
	Paths   AuthoredPaths
	Records *AuthoredStore
	store   *AuthoredStore
}

func OpenAuthoredReport(dataDir string) (*AuthoredReport, error) {
	paths, err := ResolveAuthoredPaths(dataDir)
	if err != nil {
		return nil, err
	}
	store, err := openSelectedAuthored(paths, true)
	if err != nil {
		return nil, fmt.Errorf("persistence: open read-only authored report: %w", err)
	}
	path, err := canonicalAuthoredPath(DefaultSidecarPath(paths.DataDir))
	if err != nil {
		return nil, errors.Join(err, store.Close())
	}
	return &AuthoredReport{Paths: paths, Records: store.scoped(path), store: store}, nil
}

func (r *AuthoredReport) Close() error {
	if r.store == nil {
		return nil
	}
	err := r.store.Close()
	r.store = nil
	r.Records = nil
	return err
}

func openRuntimeAuthored(dataDir string) (*AuthoredStore, error) {
	paths, err := ResolveAuthoredPaths(dataDir)
	if err != nil {
		return nil, err
	}
	return openSelectedAuthored(paths, false)
}

// Opening is serialized per owner. Healthy calls retain an already-open root;
// an initial failure has one next-call attempt, never a retry or effect replay.
func (s *AuthoredService) acquireOwnership() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrAuthoredServiceClosed
	}
	if s.store != nil {
		return nil
	}
	if s.dataDir == "" {
		return errors.New("persistence: authored data directory is empty")
	}
	paths, err := ResolveAuthoredPaths(s.dataDir)
	if err != nil {
		return err
	}
	// Legacy sources are checked only before fresh initialization. A valid
	// selection remains authoritative even if its old SQLite sources remain.
	if _, err = os.Stat(paths.Selection); errors.Is(err, os.ErrNotExist) {
		for path := range s.records {
			if _, statErr := os.Stat(path); statErr == nil {
				return fmt.Errorf("%s: %w", path, ErrAuthoredMigrationRequired)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
		}
	} else if err != nil {
		return err
	}
	store, err := s.open(paths.DataDir)
	if err != nil {
		return err
	}
	s.paths, s.store = paths, store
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
	if s.store != nil {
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
