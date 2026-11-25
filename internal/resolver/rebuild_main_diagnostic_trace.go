package resolver

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Disposable receipt, independent of child-frame and candidate-cache layout.
// One hash per original page, with ordered start, visit and end events.
// All integers are fixed-width big endian; variable strings are length framed.
// A miss is visible in the request list even though it delivers no visit.
type diagnosticPageTrace struct {
	hash hash.Hash
	call uint64
	buf  [57]byte // event tag + call + position + ordinal + SHA256(payload)
}

func newDiagnosticPageTrace(page uint64) *diagnosticPageTrace {
	p := &diagnosticPageTrace{hash: sha256.New()}
	p.hash.Write([]byte("gortex-rebuild-v3-page-trace-1"))
	p.number(page)
	return p
}

func (p *diagnosticPageTrace) number(n uint64) {
	binary.BigEndian.PutUint64(p.buf[:8], n)
	p.hash.Write(p.buf[:8])
}

func (p *diagnosticPageTrace) start(requests []store_pebble.LinkRequest) {
	p.call++
	p.buf[0] = 1
	p.hash.Write(p.buf[:1])
	p.number(p.call)
	p.number(uint64(len(requests)))
	for _, req := range requests {
		identity := diagnosticRequestIdentity(req)
		p.number(uint64(len(identity)))
		p.hash.Write([]byte(identity))
	}
}

func (p *diagnosticPageTrace) visit(position, ordinal int, payload [32]byte) {
	p.buf[0] = 2
	binary.BigEndian.PutUint64(p.buf[1:9], p.call)
	binary.BigEndian.PutUint64(p.buf[9:17], uint64(position))
	binary.BigEndian.PutUint64(p.buf[17:25], uint64(ordinal))
	copy(p.buf[25:], payload[:])
	p.hash.Write(p.buf[:])
}

func (p *diagnosticPageTrace) end(err error) {
	p.buf[0] = 3
	if err != nil {
		p.buf[0] = 4
	}
	p.hash.Write(p.buf[:1])
	p.number(p.call)
	if err != nil {
		message := err.Error()
		p.number(uint64(len(message)))
		p.hash.Write([]byte(message))
	}
}

func (p *diagnosticPageTrace) digest() string {
	return fmt.Sprintf("%x", p.hash.Sum(nil))
}

type RebuildTraceMismatch struct {
	Page     uint64 `json:"page"` // one-based original page number
	Expected string `json:"expected_sha256"`
	Actual   string `json:"actual_sha256"`
}

func (r *RebuildMainRefusalReport) pageTrace() *diagnosticPageTrace {
	if r == nil || r.TraceArm == "" {
		return nil
	}
	if r.trace == nil {
		r.trace = newDiagnosticPageTrace(r.PagesApplied + 1)
	}
	return r.trace
}

func (r *RebuildMainRefusalReport) finishPageTrace() error {
	p := r.pageTrace()
	if p == nil {
		return nil
	}
	digest := p.digest()
	r.PageTraceSHA256 = append(r.PageTraceSHA256, digest)
	r.trace = nil
	if r.TraceArm == "reference" {
		return nil
	}
	expected := ""
	page := len(r.PageTraceSHA256)
	if page <= len(r.TraceExpected) {
		expected = r.TraceExpected[page-1]
	}
	if digest == expected {
		return nil
	}
	r.TraceMismatch = &RebuildTraceMismatch{Page: uint64(page), Expected: expected, Actual: digest}
	return fmt.Errorf("v3 trace mismatch at original page %d: expected %s, actual %s", page, expected, digest)
}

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

// Estimate the charge of actual pointer slots held by import and extern
// reducers. Counts a node again for each winning slot (also when cached),
// so the peak deliberately overstates unique retained objects. Scalar
// strings, transient visit arguments and projected caller facts are excluded.
func (f *rebuildLinkFrontier) retainCandidate(slot **graph.Node, n *graph.Node) {
	if *slot == n {
		return
	}
	if r := f.diagnostic; r != nil && r.TraceArm != "" {
		if charge := store_pebble.V3NodeCharge(*slot); charge != math.MaxInt64 {
			r.heldCandidateBytes -= charge
		}
		if charge := store_pebble.V3NodeCharge(n); charge == math.MaxInt64 {
			// The walk cannot prove a charge for every map shape. Do not
			// count an unknown retained value as zero without disclosing it.
			r.UnchargeableReducerSlots++
		} else {
			r.heldCandidateBytes += charge
		}
		r.PeakReducerCandidateSlotBytes = max(r.PeakReducerCandidateSlotBytes, r.heldCandidateBytes)
	}
	*slot = n
}

func (f *rebuildLinkFrontier) releaseCandidateSlots(slots ...**graph.Node) {
	if r := f.diagnostic; r != nil && r.TraceArm != "" {
		for _, slot := range slots {
			f.retainCandidate(slot, nil)
		}
	}
}
