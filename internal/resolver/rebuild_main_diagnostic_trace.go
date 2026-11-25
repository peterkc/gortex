package resolver

import (
	"os"
	"runtime"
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
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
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

// Full v3 comparison only. Every duration is a delta of the original cumulative
// timers at the end of one original page, before its checkpoint. Checkpoint
// and pager time between pages are included in the following page's wall.
// OtherNS is the signed residual after subtracting the named outer timers;
// nested candidate callbacks may contain caller/import work, hence overlap.
// Stage/immutable/live/visit are subdivisions/overlapping views of CandidateNS.
type RebuildMainPageTiming struct {
	Page        uint64 `json:"page"`
	WallNS      int64  `json:"wall_ns"`
	CandidateNS int64  `json:"candidate_ns"`
	AdmissionNS int64  `json:"admission_ns"`
	FileBuildNS int64  `json:"file_build_ns"`
	StageNS     int64  `json:"stage_ns"`
	ImmutableNS int64  `json:"immutable_ns"`
	LiveNS      int64  `json:"live_ns"`
	VisitNS     int64  `json:"visit_ns"`
	CallerNS    int64  `json:"caller_ns"`
	ImportNS    int64  `json:"import_ns"`
	ApplyNS     int64  `json:"apply_ns"`
	OtherNS     int64  `json:"other_ns"`
}
type RebuildMainRefusalMismatch struct {
	Ordinal  int                 `json:"ordinal"`
	Expected *RebuildMainRefusal `json:"expected,omitempty"`
	Actual   *RebuildMainRefusal `json:"actual,omitempty"`
}

func (r *RebuildMainRefusalReport) recordPageTiming(stats *store_pebble.V3CandidateStats) {
	// Snapshot fields are cumulative. Empty selected pages have no link yet.
	cur := RebuildMainPageTiming{Page: r.PagesApplied + 1, WallNS: time.Since(r.started).Nanoseconds(), CandidateNS: r.CandidateElapsedNS, AdmissionNS: r.AdmissionElapsedNS, ApplyNS: r.ApplyElapsedNS}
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
	d := RebuildMainPageTiming{Page: cur.Page, WallNS: cur.WallNS - prior.WallNS, CandidateNS: cur.CandidateNS - prior.CandidateNS, AdmissionNS: cur.AdmissionNS - prior.AdmissionNS, FileBuildNS: cur.FileBuildNS - prior.FileBuildNS, StageNS: cur.StageNS - prior.StageNS, ImmutableNS: cur.ImmutableNS - prior.ImmutableNS, LiveNS: cur.LiveNS - prior.LiveNS, VisitNS: cur.VisitNS - prior.VisitNS, CallerNS: cur.CallerNS - prior.CallerNS, ImportNS: cur.ImportNS - prior.ImportNS, ApplyNS: cur.ApplyNS - prior.ApplyNS}
	d.OtherNS = d.WallNS - d.CandidateNS - d.AdmissionNS - d.FileBuildNS - d.CallerNS - d.ImportNS - d.ApplyNS
	r.PageTimings = append(r.PageTimings, d)
}
