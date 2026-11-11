package store_pebble

import (
	"context"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/storage"
)

// MutationRevision is a conservative process-local invalidation clock shared
// across all generations of one physical owner. PayloadInputRevision is narrower.
func (s *store) MutationRevision() uint64 { return s.identity.revision.Load() }

func (s *store) PayloadInputRevision() storage.PayloadInputRevision {
	return storage.NewPayloadInputRevision(s.identity.id, s.generation.id, s.generation.revision.Load(), 0, 0)
}
func (s *store) PayloadInputRevisionContext(ctx context.Context) (storage.PayloadInputRevision, error) {
	if err := contextError(ctx, "payload revision", versionRef{}); err != nil {
		return storage.PayloadInputRevision{}, err
	}
	if s.IsNilGenerationHandle() {
		return storage.PayloadInputRevision{}, fail(invalidInput, "payload revision", versionRef{}, storage.ErrCatalogInvalidValue)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return storage.PayloadInputRevision{}, pebble.ErrClosed
	}
	return s.PayloadInputRevision(), nil
}

// Sealed bases cannot be corrected in place. The later delta/correction action
// replaces their resources; until then their correction epoch is exactly zero.
func (s *store) GenerationCorrectionEpoch(int64) uint64 { return 0 }

func (s *store) AnnounceWrite() func() {
	s.identity.wanted.Add(1)
	var once sync.Once
	return func() { once.Do(func() { s.identity.wanted.Add(-1) }) }
}
func (s *store) WriteWanted() bool { return s.identity.wanted.Load() > 0 }

// SQLite VFS pages and WAL frames have no Pebble equivalent. These marks keep
// their explicit unavailable bits; Transactions is the actual native batch count.
func (s *store) WriteMark() storage.VFSIOMark {
	return storage.VFSIOMark{Transactions: s.identity.transactions.Load()}
}
func (s *store) WALWriteMark() storage.WALWriteMark { return storage.WALWriteMark{} }
func (s *store) ReaderWaitMark() storage.ReaderWaitMark {
	return storage.ReaderWaitMark{VFS: s.WriteMark()}
}

// Pebble enforces memtable/WAL backpressure inside its synchronous Commit.
// There is no separate SQLite WAL-reclaim ceiling to await. Passing the native
// mutex proves earlier commits finished; cancellation and owner close still refuse.
func (s *store) AwaitWarmupWAL(ctx context.Context) error {
	if err := contextError(ctx, "warmup write admission", versionRef{}); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return pebble.ErrClosed
	}
	return contextError(ctx, "warmup write admission", versionRef{})
}
