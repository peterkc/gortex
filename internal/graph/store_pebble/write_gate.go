package store_pebble

import (
	"sync"
	"sync/atomic"
)

// Every exclusive owner-gate acquisition counts, including lifecycle and
// analysis work. Cooperative copies yield to any queued operation.
type writeGate struct {
	mu      sync.Mutex
	waiters atomic.Int64
}

func (g *writeGate) Lock() {
	g.waiters.Add(1)
	g.mu.Lock()
	g.waiters.Add(-1)
}
func (g *writeGate) Unlock() { g.mu.Unlock() }

func (g *writeGate) TryLock() bool { return g.mu.TryLock() }
