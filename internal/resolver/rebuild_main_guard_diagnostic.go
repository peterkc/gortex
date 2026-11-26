package resolver

import (
	"context"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Values are snapshots at original page end, after page resets and before
// the existing timing/checkpoint. The process fields are bytes. VMStat is
// host-wide cumulative kernel counters, not attributable to this process.
// Missing fields are omitted and reported explicitly, never zero-filled.
type RebuildGuardBoundary struct {
	Page         uint64                                `json:"page"`
	Pending      store_pebble.RebuildPendingDiagnostic `json:"pending"`
	ProcessBytes map[string]uint64                     `json:"process_bytes"`
	VMStat       map[string]uint64                     `json:"vmstat"`
	Unavailable  []string                              `json:"unavailable,omitempty"`
	SampleNS     int64                                 `json:"sample_ns"`
}

type RebuildGuardEnvironment struct {
	THPEnabled string `json:"thp_enabled"`
	THPDefrag  string `json:"thp_defrag"`
	CGOEnabled string `json:"cgo_enabled"`
	Glibc      string `json:"glibc"`
	// Absent key means unset, present empty string means explicitly empty.
	GoEnv       map[string]string `json:"go_env"`
	Unavailable []string          `json:"unavailable,omitempty"`
}

func rebuildGuardEnvironment(ctx context.Context) *RebuildGuardEnvironment {
	e := &RebuildGuardEnvironment{GoEnv: make(map[string]string)}
	for _, name := range []string{"GOGC", "GOMEMLIMIT", "GODEBUG"} {
		if v, ok := os.LookupEnv(name); ok {
			e.GoEnv[name] = v
		}
	}
	for _, field := range []struct {
		path string
		dst  *string
	}{
		{"/sys/kernel/mm/transparent_hugepage/enabled", &e.THPEnabled},
		{"/sys/kernel/mm/transparent_hugepage/defrag", &e.THPDefrag},
	} {
		if data, err := os.ReadFile(field.path); err == nil {
			*field.dst = strings.TrimSpace(string(data))
		} else {
			e.Unavailable = append(e.Unavailable, field.path)
		}
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "CGO_ENABLED" {
				e.CGOEnabled = setting.Value
				break
			}
		}
	}
	if e.CGOEnabled == "" {
		e.Unavailable = append(e.Unavailable, "CGO_ENABLED (build info)")
	}
	// The system glibc version, not a claim that every allocation in this
	// binary uses glibc. Never turn CGO on to measure its build setting.
	if out, err := exec.CommandContext(ctx, "getconf", "GNU_LIBC_VERSION").Output(); err == nil {
		e.Glibc = strings.TrimSpace(string(out))
	} else {
		e.Unavailable = append(e.Unavailable, "getconf GNU_LIBC_VERSION")
	}
	return e
}

// parseGuardProc reads only requested numeric fields. /proc/status and
// smaps_rollup values are KiB, while /proc/vmstat values are counts.
func parseGuardProc(data string, fields []string, kib bool, dst map[string]uint64) {
	for line := range strings.SplitSeq(data, "\n") {
		words := strings.Fields(line)
		if len(words) < 2 {
			continue
		}
		key := strings.TrimSuffix(words[0], ":")
		for _, name := range fields {
			if name != key {
				continue
			}
			v, err := strconv.ParseUint(words[1], 10, 64)
			if err != nil {
				break
			}
			if kib {
				if len(words) != 3 || words[2] != "kB" || v > ^uint64(0)/1024 {
					break
				}
				v *= 1024
			}
			dst[name] = v
			break
		}
	}
}

func (s *RebuildGuardBoundary) readProc(path string, fields []string, kib bool, dst map[string]uint64) {
	if data, err := os.ReadFile(path); err == nil {
		parseGuardProc(string(data), fields, kib, dst)
	}
	for _, field := range fields {
		if _, ok := dst[field]; !ok {
			s.Unavailable = append(s.Unavailable, path+":"+field)
		}
	}
}

func (r *RebuildMainRefusalReport) recordGuardBoundary(build *store_pebble.BuildStore) {
	if r.TraceArm == "" {
		return
	}
	page := r.PagesApplied + 1
	switch page {
	case 1, 100, 200, 250, 280, 328, 392:
	default:
		return
	}
	started := time.Now()
	s := RebuildGuardBoundary{Page: page, Pending: build.RebuildPendingDiagnostic(), ProcessBytes: make(map[string]uint64), VMStat: make(map[string]uint64)}
	s.readProc("/proc/self/status", []string{"VmRSS", "RssAnon", "RssFile"}, true, s.ProcessBytes)
	s.readProc("/proc/self/smaps_rollup", []string{"AnonHugePages"}, true, s.ProcessBytes)
	s.readProc("/proc/vmstat", []string{"thp_fault_alloc", "thp_fault_fallback", "thp_collapse_alloc", "pgfault", "pgmajfault"}, false, s.VMStat)
	s.SampleNS = time.Since(started).Nanoseconds()
	r.GuardBoundaries = append(r.GuardBoundaries, s)
}
