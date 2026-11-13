package persistence

import (
	"context"
	"errors"
	"sync"
	"time"
)

// StartAccountingDrops is construction-only. It opens an untried accounting
// binding once, but does not retry an earlier failed initial load. Later authored
// calls use EnsureAvailable, whose successful open starts the same worker.
func (s *AuthoredService) StartAccountingDrops(dataDir string, records *AuthoredSidecar, report func(error)) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrAuthoredServiceClosed
	}
	if s.dropImporter != nil || records == nil || records.owner != s {
		s.mu.Unlock()
		return errors.New("persistence: accounting importer already configured or has another owner")
	}
	s.dropImporter = NewAuthoredDropImporter(dataDir, records)
	s.dropReport = report
	s.mu.Unlock()
	if err := records.OpenError(); err != nil {
		return err
	}
	if err := records.withSidecar(func(*AuthoredStore) error { return nil }); err != nil {
		return err
	}
	s.mu.Lock()
	s.startDropImporterLocked()
	s.mu.Unlock()
	return nil
}

// Called under the service admission mutex, never across I/O or callbacks.
func (s *AuthoredService) startDropImporterLocked() {
	if s.closed || s.unopened != 0 || s.dropImporter == nil || s.dropDone != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.dropCancel = cancel
	s.dropDone = make(chan struct{})
	importer, report, done := s.dropImporter, s.dropReport, s.dropDone
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var warning sync.Once
		for {
			if ctx.Err() != nil {
				return
			}
			if _, err := importer.Import(ctx, time.Now()); err != nil && ctx.Err() == nil && report != nil {
				warning.Do(func() { report(err) })
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}
