package store_pebble

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"
)

type V3CacheStats struct {
	Loads                uint64 `json:"loads"`
	Hits                 uint64 `json:"hits"`
	LoadBytes            int64  `json:"load_bytes"`
	LoadNS               int64  `json:"load_ns"`
	FinalDrained         uint64 `json:"final_drained"`
	Evictions            uint64 `json:"evictions"`
	UnretainedLoads      uint64 `json:"unretained_loads"`
	PeakRetained         int64  `json:"peak_retained"`
	Retained             int64  `json:"retained"`
	IndexBytes           int64  `json:"index_bytes"`
	FixedBytes           int64  `json:"fixed_bytes"`
	IndexSlots           int    `json:"index_slots"`
	PieceCount           uint64 `json:"piece_count"`
	PeakReserve          int64  `json:"peak_reserve"`
	UnboundedLoads       uint64 `json:"unbounded_loads"`
	UnboundedBytes       int64  `json:"unbounded_bytes"`
	UnboundedPeakReserve int64  `json:"unbounded_peak_reserve"`
}
type V3ChargeFlagStats struct {
	ElapsedNS        int64  `json:"elapsed_ns"`
	QualifiedEntries uint64 `json:"qualified_entries"`
	ScopedEntries    uint64 `json:"scoped_entries"`
	NodeGets         uint64 `json:"node_gets"`
	FlaggedScopes    uint64 `json:"flagged_scopes"`
}

type V3CandidateStats struct {
	FlagScan         V3ChargeFlagStats `json:"flag_scan"`
	Budget           int64             `json:"budget"`
	FileBuildNS      int64             `json:"file_build_ns"`
	ImmutableNS      int64             `json:"immutable_ns"`
	LiveNS           int64             `json:"live_ns"`
	StageNS          int64             `json:"stage_ns"`
	VisitNS          int64             `json:"visit_ns"`
	Cache            V3CacheStats      `json:"cache"`
	Pairs            uint64            `json:"pairs"`
	Misses           uint64            `json:"misses"`
	ScratchChecks    uint64            `json:"scratch_checks"`
	ScratchFileBytes int64             `json:"scratch_file_bytes"`
	ScratchRemoved   bool              `json:"scratch_removed"`
	Closed           bool              `json:"closed"`
}

func (c *v3Cache) diagnosticRetained() int64 {
	if c.closed {
		return 0
	}
	return v3Alloc(int64(unsafe.Sizeof(*c))) + c.indexBytes + c.gens[0].charge + c.gens[1].charge
}
func (s *RebuildLink) V3Stats() *V3CandidateStats {
	v := s.v3
	v.mu.Lock()
	defer v.mu.Unlock()
	out := v.stats
	out.Cache.Retained = v.cache.diagnosticRetained()
	out.Closed = v.cache.closed
	return &out
}

// The only owned pass file after construction is the immutable candidate SST. Inspect actual filesystem, not just logical counters.
func (s *RebuildLink) CheckDiagnosticScratch(closed bool) error {
	v := s.v3
	v.mu.Lock()
	defer v.mu.Unlock()
	if closed {
		_, err := os.Stat(s.dir)
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("candidate directory still present after close: %v", err)
		}
		v.stats.ScratchRemoved = true
		return nil
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	if len(entries) != 1 || entries[0].Name() != "v3.sst" || entries[0].IsDir() {
		return fmt.Errorf("unexpected candidate scratch entries %v", entries)
	}
	info, err := os.Stat(filepath.Join(s.dir, "v3.sst"))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("candidate file not regular")
	}
	if v.stats.ScratchChecks != 0 && v.stats.ScratchFileBytes != info.Size() {
		return errors.New("candidate file changed size")
	}
	v.stats.ScratchFileBytes = info.Size()
	v.stats.ScratchChecks++
	return nil
}
