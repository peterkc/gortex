package contracts

import (
	"math"
	"unsafe"
)

// RebuildCharge is a before-growth reservation for the checked rebuild join.
// Native callers don't carry a ledger.
type RebuildCharge func(what string, bytes uint64) error

func (charge RebuildCharge) reserve(what string, bytes uint64) error {
	if charge == nil {
		return nil
	}
	return charge(what, bytes)
}

// RebuildChargeScope holds successful debits for a temporary collection or
// copy. Escaping backing is charged separately to its longer-lived owner.
type RebuildChargeScope struct {
	charge  RebuildCharge
	release func(uint64)
	held    uint64
}

func (charge RebuildCharge) Scope(release func(uint64)) RebuildChargeScope {
	return RebuildChargeScope{charge: charge, release: release}
}

func (s *RebuildChargeScope) Reserve(what string, n uint64) error {
	if s.charge == nil {
		return nil
	}
	if err := s.charge(what, n); err != nil {
		return err
	}
	s.held += n
	return nil
}

func (s *RebuildChargeScope) Release(n uint64) {
	if s.charge != nil {
		if n > s.held {
			panic("rebuild charge scope underflow")
		}
		s.held -= n
		s.release(n)
	}
}

func (s *RebuildChargeScope) Close() {
	s.Release(s.held)
}

// RebuildSize and RebuildSum saturate so an overflow cannot pass admission.
func RebuildSize(n, width uint64) uint64 {
	if width != 0 && n > math.MaxUint64/width {
		return math.MaxUint64
	}
	return n * width
}

func RebuildSum(parts ...uint64) uint64 {
	var total uint64
	for _, n := range parts {
		if n > math.MaxUint64-total {
			return math.MaxUint64
		}
		total += n
	}
	return total
}

// RebuildMapBytes prices slots, controls and old/new tables for a map with
// at most n distinct inserts and no deletes. D160 excludes the directory.
func RebuildMapBytes[K comparable, V any](n uint64) uint64 {
	var slot struct {
		key   K
		value V
	}
	width := uint64(unsafe.Sizeof(slot)) + 2 // controls and slot alignment
	// Below the first split, a single table's live and replacement slots
	// fit in 4*n. A split needs 896 keys (7/8 of 1024 slots); split key
	// sets at any one depth are disjoint. Include a spare table in flight.
	tables := uint64(1)
	if n > 896 {
		tables = 2 + 64*((n-1)/896)
	}
	return RebuildSum(64, RebuildSize(tables, RebuildSum(64, RebuildSize(min(2048, max(8, RebuildSize(n, 4))), width))))
}

// RebuildAppendBytes includes old and new backing during growth; charge
// once per appended element, or once for an upper bound on the whole list.
func RebuildAppendBytes[T any](n uint64) uint64 {
	var value T
	return RebuildSize(n, 8*uint64(unsafe.Sizeof(value)))
}

const rebuildPrinterBytes = 64<<10 + 256

func (r *Registry) ReserveRebuildInsert(charge RebuildCharge, c Contract) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var total uint64
	add := func(index map[string][]Contract, key string) {
		if _, exists := index[key]; !exists {
			n := uint64(len(index))
			total = RebuildSum(total, RebuildMapBytes[string, []Contract](n+1)-RebuildMapBytes[string, []Contract](n))
		}
		total = RebuildSum(total, RebuildAppendBytes[Contract](1))
	}
	add(r.byID, c.ID)
	add(r.byRepo, c.RepoPrefix)
	add(r.byFilePath, c.FilePath)
	add(r.byWorkspace, c.EffectiveWorkspace())
	if c.SymbolID != "" {
		add(r.bySymbol, c.SymbolID)
	}
	return charge.reserve("registry indexes", total)
}

func (r *Registry) ReserveRebuildReplace(charge RebuildCharge, list []Contract) error {
	// Handler replacement keeps ID, repo, file and workspace buckets. It
	// can open new symbol keys and rebuild all five backing arrays.
	r.mu.RLock()
	n := uint64(len(r.bySymbol))
	r.mu.RUnlock()
	return charge.reserve("handler replacement indexes", RebuildSum(
		RebuildAppendBytes[Contract](RebuildSize(uint64(len(list)), 5)),
		RebuildMapBytes[string, []Contract](n+uint64(len(list)))-RebuildMapBytes[string, []Contract](n),
	))
}

func (r *Registry) RebuildAll(charge RebuildCharge) ([]Contract, error) {
	if charge == nil {
		return r.All(), nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var count, keys uint64
	for _, list := range r.byID {
		count = RebuildSum(count, uint64(len(list)))
		for _, c := range list {
			keys = RebuildSum(keys, 19, uint64(len(c.ID)), uint64(len(c.FilePath)), uint64(len(c.SymbolID)), uint64(len(c.Role)))
		}
	}
	if err := charge("registry snapshot", RebuildSum(keys, RebuildSize(count, uint64(unsafe.Sizeof(Contract{}))), RebuildMapBytes[string, bool](count))); err != nil {
		return nil, err
	}
	return r.allLocked(make([]Contract, 0, int(count))), nil
}

func (r *Registry) RebuildByID(charge RebuildCharge, id string) ([]Contract, error) {
	if charge == nil {
		return r.ByID(id), nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	src := r.byID[id]
	if err := charge("registry bucket snapshot", RebuildSize(uint64(len(src)), uint64(unsafe.Sizeof(Contract{})))); err != nil {
		return nil, err
	}
	out := make([]Contract, len(src))
	copy(out, src)
	return out, nil
}
