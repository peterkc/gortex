package persistence

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/pathkey"
)

var ErrAuthoredServiceClosed = errors.New("persistence: authored service is closed")

// AuthoredService owns the daemon's SQLite handles until the records step moves
// them into the selected authored DB. It does not import or change their paths.
// Each record call borrows the owner until completion; Close joins those calls.
type AuthoredService struct {
	dataDir      string
	paths        AuthoredPaths
	lock         *pebble.Lock
	mu           sync.Mutex // admission and bindings only; never held across SQL
	records      map[string]*AuthoredSidecar
	unopened     int
	users        sync.WaitGroup
	closed       bool
	closeOnce    sync.Once
	closeErr     error
	dropImporter *AuthoredDropImporter
	dropCancel   context.CancelFunc
	dropDone     chan struct{}
	dropReport   func(error)
	open         func(string) (*SidecarStore, error)
}

func NewAuthoredService(dataDir string) *AuthoredService {
	return &AuthoredService{dataDir: dataDir, records: make(map[string]*AuthoredSidecar), open: OpenSidecar}
}

// Sidecar binds a stable record-interface adapter. Opening is lazy, so an open
// failure never prevents graph construction or replaces persistence with memory.
func (s *AuthoredService) Sidecar(path string) *AuthoredSidecar {
	path = pathkey.CanonicalPath(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if records := s.records[path]; records != nil {
		return records
	}
	records := &AuthoredSidecar{owner: s, path: path}
	s.records[path] = records
	s.unopened++
	return records
}

// SidecarPaths snapshots the current SQLite bindings, including failed/lazy
// opens. It grants no access and is used to verify an owner's path isolation.
func (s *AuthoredService) SidecarPaths() []string {
	s.mu.Lock()
	paths := make([]string, 0, len(s.records))
	for path := range s.records {
		paths = append(paths, path)
	}
	s.mu.Unlock()
	sort.Strings(paths)
	return paths
}

// EnsureAvailable tries each unopened binding once. Successful handles are
// never reopened or replayed. The per-binding lock serializes concurrent opens.
// A healthy service checks only admission state, without scans or SQL.
func (s *AuthoredService) EnsureAvailable() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrAuthoredServiceClosed
	}
	if s.unopened == 0 {
		held := s.lock != nil
		s.mu.Unlock()
		if held {
			return nil
		}
		return s.acquireOwnership()
	}
	records := make([]*AuthoredSidecar, 0, len(s.records))
	for _, record := range s.records {
		records = append(records, record)
	}
	s.mu.Unlock()
	sort.Slice(records, func(i, j int) bool { return records[i].path < records[j].path })
	for _, record := range records {
		if err := record.withSidecar(func(*SidecarStore) error { return nil }); err != nil {
			return err
		}
	}
	return nil
}

// Close stops admission, joins every borrowed call and closes the actual SQL
// handles. Callers stop/join their producers before releasing this owner.
func (s *AuthoredService) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		records := make([]*AuthoredSidecar, 0, len(s.records))
		for _, record := range s.records {
			records = append(records, record)
		}
		cancel, done := s.dropCancel, s.dropDone
		s.mu.Unlock()
		if cancel != nil {
			cancel()
			<-done
		}
		s.users.Wait()
		sort.Slice(records, func(i, j int) bool { return records[i].path < records[j].path })
		var errs []error
		for _, r := range records {
			if r.store != nil {
				if err := r.store.Close(); err != nil {
					errs = append(errs, fmt.Errorf("authored sidecar %s: %w", r.path, err))
				}
			}
		}
		if s.lock != nil {
			errs = append(errs, s.lock.Close())
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// AuthoredSidecar implements the existing record seams, not another CRUD layer.
// A failed open keeps its cause and is tried once on the next record call.
// There is no background retry and an admitted mutation is never replayed.
type AuthoredSidecar struct {
	owner   *AuthoredService
	path    string
	mu      sync.Mutex // serializes open/reopen, not ordinary SQL operations
	store   *SidecarStore
	openErr error
}

func (r *AuthoredSidecar) withSidecar(call func(*SidecarStore) error) error {
	r.owner.mu.Lock()
	if r.owner.closed {
		r.owner.mu.Unlock()
		return ErrAuthoredServiceClosed
	}
	r.owner.users.Add(1)
	r.owner.mu.Unlock()
	defer r.owner.users.Done()
	r.mu.Lock()
	if r.store == nil {
		r.openErr = r.owner.acquireOwnership()
		if r.openErr == nil {
			r.store, r.openErr = r.owner.open(r.path)
		}
		if r.openErr == nil {
			r.owner.mu.Lock()
			r.owner.unopened--
			r.owner.startDropImporterLocked()
			r.owner.mu.Unlock()
		}
	}
	store, err := r.store, r.openErr
	r.mu.Unlock()
	if err != nil {
		return err
	}
	return call(store)
}

// OpenError observes the last open cause without attempting another open.
func (r *AuthoredSidecar) OpenError() error {
	r.owner.mu.Lock()
	closed := r.owner.closed
	r.owner.mu.Unlock()
	if closed {
		return ErrAuthoredServiceClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.openErr
}

// Close releases no owner: ledger borrowers stop themselves before the shared
// service closes all handles. Other managers may still use this same adapter.
func (r *AuthoredSidecar) Close() error { return nil }
