package savings

import "sync"

// ledgerOwner stops/join this borrower's calls and timer before service close.
// Admission and WaitGroup.Add share the same lock as the closing transition.
type ledgerOwner struct {
	mu        sync.Mutex
	closing   bool
	users     sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

// NewWithRecords borrows a daemon-owned ledger. Close joins its own accounting
// users and flushes the buffer, but leaves the record service's handle open.
func NewWithRecords(records ledgerRecords) *Store {
	return newStore(records, &ledgerOwner{})
}

func (o *ledgerOwner) begin() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closing {
		return false
	}
	o.users.Add(1)
	return true
}

func (s *Store) closeBorrowed() error {
	o := s.owner
	o.closeOnce.Do(func() {
		o.mu.Lock()
		o.closing = true
		o.mu.Unlock()
		o.users.Wait()
		s.mu.Lock()
		batch := s.takeLocked()
		s.mu.Unlock()
		o.closeErr = s.commit(batch)
		openStoresMu.Lock()
		delete(openStores[s.sc], s)
		if len(openStores[s.sc]) == 0 {
			delete(openStores, s.sc)
		}
		openStoresMu.Unlock()
	})
	return o.closeErr
}
