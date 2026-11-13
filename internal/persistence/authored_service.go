package persistence

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/zzet/gortex/internal/pathkey"
)

var ErrAuthoredServiceClosed = errors.New("persistence: authored service is closed")

// AuthoredService owns the daemon's one selected authored Pebble DB. Legacy
// sidecar paths are namespace identities, never writable database locations.
// Each record call borrows the owner until completion; Close joins those calls.
type AuthoredService struct {
	dataDir      string
	paths        AuthoredPaths
	store        *AuthoredStore
	mu           sync.Mutex // admission and bindings; root open is serialized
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
	open         func(string) (*AuthoredStore, error)
}

func NewAuthoredService(dataDir string) *AuthoredService {
	return &AuthoredService{dataDir: dataDir, records: make(map[string]*AuthoredSidecar), open: openRuntimeAuthored}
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

// SidecarPaths snapshots the former sidecar namespace bindings, including failed/lazy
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
// A healthy service checks only admission state, without scans or I/O.
func (s *AuthoredService) EnsureAvailable() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrAuthoredServiceClosed
	}
	if s.unopened == 0 {
		held := s.store != nil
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
		if err := record.withSidecar(func(*AuthoredStore) error { return nil }); err != nil {
			return err
		}
	}
	return nil
}

// Close stops admission, joins every borrowed call and closes the actual DB
// before releasing its native lock. Callers stop/join their producers before releasing this owner.
func (s *AuthoredService) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true

		cancel, done := s.dropCancel, s.dropDone
		s.mu.Unlock()
		if cancel != nil {
			cancel()
			<-done
		}
		s.users.Wait()
		if s.store != nil {
			s.closeErr = s.store.Close()
		}
	})
	return s.closeErr
}

// AuthoredSidecar implements the existing record seams, not another CRUD layer.
// A failed open keeps its cause and is tried once on the next record call.
// There is no background retry and an admitted mutation is never replayed.
type AuthoredSidecar struct {
	owner   *AuthoredService
	path    string
	mu      sync.Mutex // serializes open/reopen, not ordinary record operations
	store   *AuthoredStore
	openErr error
}

func (r *AuthoredSidecar) withSidecar(call func(*AuthoredStore) error) error {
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
			r.store = r.owner.store.scoped(r.path)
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
