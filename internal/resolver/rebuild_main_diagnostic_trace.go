package resolver

import (
	"fmt"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// HeapAlloc is sampled at original page boundaries, not continuously. On
// Linux VmHWM is the process's resident high-water mark, including pre-main.
func (r *RebuildMainRefusalReport) sampleTraceMemory() {
	if r == nil || r.TraceArm == "" {
		return
	}
	started := time.Now()
	defer func() { r.Extra.MemorySampleNS += time.Since(started).Nanoseconds() }()
	var mem runtime.MemStats
	readStarted := time.Now()
	runtime.ReadMemStats(&mem)
	r.Extra.ReadMemStatsNS += time.Since(readStarted).Nanoseconds()
	r.memory = diagnosticMemory{GC: uint64(mem.NumGC), PauseNS: mem.PauseTotalNs, HeapReleased: mem.HeapReleased, HeapAlloc: mem.HeapAlloc, TotalAlloc: mem.TotalAlloc}
	var sample = [1]metrics.Sample{{Name: "/cpu/classes/scavenge/total:cpu-seconds"}}
	metrics.Read(sample[:])
	if sample[0].Value.Kind() == metrics.KindFloat64 {
		r.memory.ScavengeCPU = sample[0].Value.Float64()
		r.memory.ScavengeAvailable = true
	}
	r.MemorySamples++
	r.PeakSampledHeapBytes = max(r.PeakSampledHeapBytes, mem.HeapAlloc)
	if status, err := os.ReadFile("/proc/self/status"); err == nil {
		for line := range strings.SplitSeq(string(status), "\n") {
			if rest, ok := strings.CutPrefix(line, "VmHWM:"); ok {
				fields := strings.Fields(rest)
				if len(fields) == 2 && fields[1] == "kB" {
					if kb, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
						r.PeakRSSBytes = max(r.PeakRSSBytes, 1024*kb)
					}
				}
				break
			}
		}
	}
}

// Cumulative diagnostic-only timers. Selector excludes directly measured digest
// and checkpoint time. Pager is between callback return and next callback entry.
// Checkpoint measures actual hash/update+encoding/write/sync; throttle checks are residual.
type RebuildMainExtraTiming struct {
	PagerNS            int64 `json:"pager_ns"`
	SelectorNS         int64 `json:"selector_ns"`
	DigestNS           int64 `json:"digest_ns"`
	GuardPlaceholderNS int64 `json:"guard_placeholder_ns"`
	CandidateResetNS   int64 `json:"candidate_reset_ns"`
	CallerResetNS      int64 `json:"caller_reset_ns"`
	MemorySampleNS     int64 `json:"memory_sample_ns"`
	ReadMemStatsNS     int64 `json:"read_mem_stats_ns"`
	ScratchCheckNS     int64 `json:"scratch_check_ns"`
	CheckpointNS       int64 `json:"checkpoint_ns"`
	ResourceSampleNS   int64 `json:"resource_sample_ns"`
}

func (x RebuildMainExtraTiming) delta(p RebuildMainExtraTiming) RebuildMainExtraTiming {
	return RebuildMainExtraTiming{PagerNS: x.PagerNS - p.PagerNS, SelectorNS: x.SelectorNS - p.SelectorNS, DigestNS: x.DigestNS - p.DigestNS, GuardPlaceholderNS: x.GuardPlaceholderNS - p.GuardPlaceholderNS, CandidateResetNS: x.CandidateResetNS - p.CandidateResetNS, CallerResetNS: x.CallerResetNS - p.CallerResetNS, MemorySampleNS: x.MemorySampleNS - p.MemorySampleNS, ReadMemStatsNS: x.ReadMemStatsNS - p.ReadMemStatsNS, ScratchCheckNS: x.ScratchCheckNS - p.ScratchCheckNS, CheckpointNS: x.CheckpointNS - p.CheckpointNS, ResourceSampleNS: x.ResourceSampleNS - p.ResourceSampleNS}
}

type diagnosticMemory struct {
	GC, PauseNS, HeapReleased, HeapAlloc, TotalAlloc uint64
	ScavengeCPU                                      float64
	ScavengeAvailable                                bool
}

// RUSAGE_SELF covers the process and all its goroutines, not external D20.
// Deltas use consecutive original-page boundaries; memory values use the
// existing sample immediately before reset. Released bytes can fall on reuse.
type RebuildMainPageResources struct {
	MinorFaults            int64   `json:"minor_faults"`
	MajorFaults            int64   `json:"major_faults"`
	GCCycles               uint64  `json:"gc_cycles"`
	GCPauseNS              uint64  `json:"gc_pause_ns"`
	HeapReleasedBytes      uint64  `json:"heap_released_bytes"`
	HeapReleasedDeltaBytes int64   `json:"heap_released_delta_bytes"`
	HeapAllocBytes         uint64  `json:"heap_alloc_bytes"`
	AllocatedBytes         uint64  `json:"allocated_bytes"`
	ScavengeCPUS           float64 `json:"scavenge_cpu_s"`
}
type diagnosticResourceSample struct {
	minor, major int64
	memory       diagnosticMemory
}

func (r *RebuildMainRefusalReport) resourceSample() (diagnosticResourceSample, error) {
	if r.TraceArm == "" {
		return diagnosticResourceSample{}, nil
	}
	if !r.memory.ScavengeAvailable {
		return diagnosticResourceSample{}, fmt.Errorf("diagnostic scavenge CPU metric unavailable")
	}
	started := time.Now()
	defer func() { r.Extra.ResourceSampleNS += time.Since(started).Nanoseconds() }()
	minor, major, err := diagnosticPageFaults()
	return diagnosticResourceSample{minor: minor, major: major, memory: r.memory}, err
}
func (s diagnosticResourceSample) delta(p diagnosticResourceSample) (RebuildMainPageResources, error) {
	m, old := s.memory, p.memory
	if s.minor < p.minor || s.major < p.major || m.GC < old.GC || m.PauseNS < old.PauseNS || m.TotalAlloc < old.TotalAlloc || m.ScavengeCPU < old.ScavengeCPU {
		return RebuildMainPageResources{}, fmt.Errorf("diagnostic cumulative resource counter moved backwards")
	}
	return RebuildMainPageResources{MinorFaults: s.minor - p.minor, MajorFaults: s.major - p.major, GCCycles: m.GC - old.GC, GCPauseNS: m.PauseNS - old.PauseNS, HeapReleasedBytes: m.HeapReleased, HeapReleasedDeltaBytes: int64(m.HeapReleased) - int64(old.HeapReleased), HeapAllocBytes: m.HeapAlloc, AllocatedBytes: m.TotalAlloc - old.TotalAlloc, ScavengeCPUS: m.ScavengeCPU - old.ScavengeCPU}, nil
}

// Every duration is a delta of cumulative timers at the end of one original
// page, before its checkpoint. Checkpoint and pager time between pages are
// included in the following page's wall. OtherNS is the prior signed residual;
// caller/import work can overlap candidate callbacks. ReadMemStatsNS is a
// subset of MemorySampleNS, not an additional component.
type RebuildMainPageTiming struct {
	Extra       RebuildMainExtraTiming              `json:"extra"`
	Resources   RebuildMainPageResources            `json:"resources"`
	GuardWork   store_pebble.RebuildGuardDiagnostic `json:"guard_work"`
	Page        uint64                              `json:"page"`
	WallNS      int64                               `json:"wall_ns"`
	CandidateNS int64                               `json:"candidate_ns"`
	AdmissionNS int64                               `json:"admission_ns"`
	FileBuildNS int64                               `json:"file_build_ns"`
	StageNS     int64                               `json:"stage_ns"`
	ImmutableNS int64                               `json:"immutable_ns"`
	LiveNS      int64                               `json:"live_ns"`
	VisitNS     int64                               `json:"visit_ns"`
	CallerNS    int64                               `json:"caller_ns"`
	ImportNS    int64                               `json:"import_ns"`
	ApplyNS     int64                               `json:"apply_ns"`
	OtherNS     int64                               `json:"other_ns"`
}
type RebuildMainRefusalMismatch struct {
	Ordinal  int                 `json:"ordinal"`
	Expected *RebuildMainRefusal `json:"expected,omitempty"`
	Actual   *RebuildMainRefusal `json:"actual,omitempty"`
}

func (r *RebuildMainRefusalReport) recordPageTiming(stats *store_pebble.V3CandidateStats) error {
	sample, err := r.resourceSample()
	if err != nil {
		return err
	}
	resources, err := sample.delta(r.lastResource)
	if err != nil {
		return err
	}
	r.lastResource = sample
	// Snapshot fields are cumulative. Empty selected pages have no link yet.
	cur := RebuildMainPageTiming{Extra: r.Extra, Page: r.PagesApplied + 1, WallNS: time.Since(r.started).Nanoseconds(), CandidateNS: r.CandidateElapsedNS, AdmissionNS: r.AdmissionElapsedNS, ApplyNS: r.ApplyElapsedNS}
	if r.OtherWork != nil {
		cur.CallerNS = r.OtherWork.CallerElapsedNS
		cur.ImportNS = r.OtherWork.ImportElapsedNS
	}
	if stats != nil {
		cur.FileBuildNS = stats.FileBuildNS
		cur.StageNS = stats.StageNS
		cur.ImmutableNS = stats.ImmutableNS
		cur.LiveNS = stats.LiveNS
		cur.VisitNS = stats.VisitNS
	}
	prior := r.lastTiming
	r.lastTiming = cur
	d := RebuildMainPageTiming{Extra: cur.Extra.delta(prior.Extra), Resources: resources, Page: cur.Page, WallNS: cur.WallNS - prior.WallNS, CandidateNS: cur.CandidateNS - prior.CandidateNS, AdmissionNS: cur.AdmissionNS - prior.AdmissionNS, FileBuildNS: cur.FileBuildNS - prior.FileBuildNS, StageNS: cur.StageNS - prior.StageNS, ImmutableNS: cur.ImmutableNS - prior.ImmutableNS, LiveNS: cur.LiveNS - prior.LiveNS, VisitNS: cur.VisitNS - prior.VisitNS, CallerNS: cur.CallerNS - prior.CallerNS, ImportNS: cur.ImportNS - prior.ImportNS, ApplyNS: cur.ApplyNS - prior.ApplyNS}
	d.OtherNS = d.WallNS - d.CandidateNS - d.AdmissionNS - d.FileBuildNS - d.CallerNS - d.ImportNS - d.ApplyNS
	d.GuardWork = r.guardPage
	r.guardPage = store_pebble.RebuildGuardDiagnostic{}
	r.PageTimings = append(r.PageTimings, d)
	return nil
}
