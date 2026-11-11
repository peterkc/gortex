package store_pebble

import (
	"context"
	"errors"
	"slices"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/storage"
)

// This window observes native committed AddBatch work. It changes neither
// durability nor indexing: every native batch keeps its normal synchronous commit.
func (s *store) BeginGenerationBulkLoad(id int64) (bool, error) {
	if s.IsNilGenerationHandle() || id <= 0 {
		return false, storage.ErrCatalogInvalidValue
	}
	target, err := s.generationStore(id)
	if err != nil {
		return false, err
	}
	if target == nil {
		return false, storage.ErrCatalogInvalidValue
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	if s.identity.bulk != nil {
		return false, nil
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	if target.closed {
		return false, pebble.ErrClosed
	}
	if target.admit != nil {
		if err := target.admit(); err != nil {
			return false, err
		}
	}
	if err := target.Err(); err != nil {
		return false, err
	}
	populated := false
	err = baseRows{target.db}.scan(nil, func(key, _ []byte) (bool, error) {
		if len(key) == 1 && key[0] == 'V' {
			return true, nil
		}
		populated = true
		return false, nil
	})
	if err != nil {
		return false, err
	}
	if populated {
		return false, storage.ErrGenerationBulkLoadPopulated
	}
	if s.identity.counters == nil {
		s.identity.counters = map[int64]storage.GenerationWriteCounters{}
	}
	s.identity.counters[id] = storage.GenerationWriteCounters{GenerationID: id, WindowOpened: true}
	s.identity.bulk = target.baseCore
	if len(s.identity.counters) > 256 {
		oldest := id
		for generation := range s.identity.counters {
			if generation < oldest {
				oldest = generation
			}
		}
		delete(s.identity.counters, oldest)
	}
	return true, nil
}
func (s *store) EndGenerationBulkLoad() error {
	if s.IsNilGenerationHandle() {
		return storage.ErrCatalogInvalidValue
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return pebble.ErrClosed
	}
	if s.identity.bulk != nil && (s.ViewGeneration() == 0 || s.identity.bulk == s.baseCore) {
		s.identity.bulk = nil
	}
	return nil
}

// StatementRowChanges stays zero: it is SQLite's total_changes(), not a native
// KV count. WindowOpened, payload rows and batches are measured independently.
func (s *store) TakeGenerationWriteCounters(id int64) (storage.GenerationWriteCounters, bool) {
	if s.IsNilGenerationHandle() {
		return storage.GenerationWriteCounters{}, false
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	value, ok := s.identity.counters[id]
	delete(s.identity.counters, id)
	return value, ok
}
func (s *store) noteBulkCommit(w *baseWrite) {
	if !w.bulkBatch || s.identity.bulk != s.baseCore {
		return
	}
	id := s.ViewGeneration()
	value, ok := s.identity.counters[id]
	if !ok {
		return
	}
	value.BulkNodeRows += w.bulkNodes
	value.BulkEdgeRows += w.bulkEdges
	value.Batches++
	s.identity.counters[id] = value
}
func (s *store) noteNativeWriteFailure(err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if s.identity.failures == nil {
		s.identity.failures = map[int64]string{}
	}
	s.identity.failures[s.ViewGeneration()] = "graph storage write failed; see daemon log"
}
func (s *store) StorageFailures() []storage.StorageFailure {
	if s.IsNilGenerationHandle() {
		return nil
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	var out []storage.StorageFailure
	for id, reason := range s.identity.failures {
		out = append(out, storage.StorageFailure{GenerationID: id, Reason: reason})
	}
	slices.SortFunc(out, func(a, b storage.StorageFailure) int {
		if a.GenerationID < b.GenerationID {
			return -1
		}
		if a.GenerationID > b.GenerationID {
			return 1
		}
		return 0
	})
	return out
}
