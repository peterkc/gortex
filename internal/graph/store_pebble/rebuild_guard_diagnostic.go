package store_pebble

import "time"

// Disposable trace only. All nested spans are inclusive, and RUSAGE_SELF
// includes other goroutines running during the span. Sum like spans across
// calls/pages; do not sum parent and child spans. Count failed samples rather
// than treating them as measured zeros. No diagnostic sampler changes an
// operation's original return value.
type RebuildGuardSpan struct {
	Calls        uint64 `json:"calls"`
	WallNS       int64  `json:"wall_ns"`
	MinorFaults  int64  `json:"minor_faults"`
	UserCPUNS    int64  `json:"user_cpu_ns"`
	SystemCPUNS  int64  `json:"system_cpu_ns"`
	SampleErrors uint64 `json:"sample_errors"`
}

type guardUsage struct {
	minor, user, system int64
}

type RebuildGuardSpanStart struct {
	at    time.Time
	usage guardUsage
	ok    bool
}

func (s *RebuildGuardSpan) Begin() RebuildGuardSpanStart {
	u, ok := rebuildGuardUsage()
	return RebuildGuardSpanStart{at: time.Now(), usage: u, ok: ok}
}

func (s *RebuildGuardSpan) End(start RebuildGuardSpanStart) {
	s.WallNS += time.Since(start.at).Nanoseconds()
	u, ok := rebuildGuardUsage()
	s.Calls++
	if !start.ok || !ok || u.minor < start.usage.minor || u.user < start.usage.user || u.system < start.usage.system {
		s.SampleErrors++
		return
	}
	s.MinorFaults += u.minor - start.usage.minor
	s.UserCPUNS += u.user - start.usage.user
	s.SystemCPUNS += u.system - start.usage.system
}

// One original page; the sole main writer resets this in place between
// pages, leaving the pointer held by the placeholder and guard valid.
type RebuildGuardDiagnostic struct {
	Capture     RebuildGuardSpan `json:"capture"`
	Record      RebuildGuardSpan `json:"record"`
	Link        RebuildGuardSpan `json:"link"`
	Claim       RebuildGuardSpan `json:"claim"`
	ClaimVisit  RebuildGuardSpan `json:"claim_visit"`
	ClaimRows   uint64           `json:"claim_rows"`
	DeleteRange RebuildGuardSpan `json:"delete_range"`
	Put         RebuildGuardSpan `json:"put"`
	Flush       RebuildGuardSpan `json:"flush"`
	GuardAppend RebuildGuardSpan `json:"guard_append"`
	SpoolAppend RebuildGuardSpan `json:"spool_append"`
	SpoolSpill  RebuildGuardSpan `json:"spool_spill"`
}

// Pebble v2.1.7 only exposes a combined approximate tombstone count, not
// a standalone range tombstone count. Block cache metrics can be shared
// across DB handles; flush/compaction/LSM counts are for pending.
type RebuildPendingDiagnostic struct {
	MemTableCount              int64  `json:"memtable_count"`
	MemTableBytes              uint64 `json:"memtable_bytes"`
	ZombieMemTableCount        int64  `json:"zombie_memtable_count"`
	ZombieMemTableBytes        uint64 `json:"zombie_memtable_bytes"`
	FlushCount                 int64  `json:"flush_count"`
	FlushInProgress            int64  `json:"flush_in_progress"`
	L0Files                    int64  `json:"l0_files"`
	L0Sublevels                int32  `json:"l0_sublevels"`
	TombstoneCount             uint64 `json:"tombstone_count"`
	RangeKeySetsCount          uint64 `json:"range_key_sets_count"`
	RangeDeletionBytesEstimate uint64 `json:"range_deletion_bytes_estimate"`
	BlockCacheBytes            int64  `json:"block_cache_bytes"`
	BlockCacheHits             int64  `json:"block_cache_hits"`
	BlockCacheMisses           int64  `json:"block_cache_misses"`
	CompactionCount            int64  `json:"compaction_count"`
	CompactionInProgress       int64  `json:"compaction_in_progress"`
}

// Called only by the serial diagnostic frontier while pending is live.
func (b *BuildStore) RebuildPendingDiagnostic() RebuildPendingDiagnostic {
	m := b.pending.Metrics()
	return RebuildPendingDiagnostic{
		MemTableCount: m.MemTable.Count, MemTableBytes: m.MemTable.Size,
		ZombieMemTableCount: m.MemTable.ZombieCount, ZombieMemTableBytes: m.MemTable.ZombieSize,
		FlushCount: m.Flush.Count, FlushInProgress: m.Flush.NumInProgress,
		L0Files: m.Levels[0].TablesCount, L0Sublevels: m.Levels[0].Sublevels,
		TombstoneCount: m.Keys.TombstoneCount, RangeKeySetsCount: m.Keys.RangeKeySetsCount,
		RangeDeletionBytesEstimate: m.Table.Garbage.RangeDeletionsBytesEstimate,
		BlockCacheBytes:            m.BlockCache.Size, BlockCacheHits: m.BlockCache.Hits, BlockCacheMisses: m.BlockCache.Misses,
		CompactionCount: m.Compact.Count, CompactionInProgress: m.Compact.NumInProgress,
	}
}
