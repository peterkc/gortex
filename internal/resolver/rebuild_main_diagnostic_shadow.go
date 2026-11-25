package resolver

import (
	"encoding/binary"
	"errors"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	shadowEntryCap     = 4096
	shadowByteCap      = 16 << 20
	shadowSeenEntryCap = 8192
	shadowSeenByteCap  = 32 << 20
)

// Full diagnostic only. This shadow never stores or reuses candidate payloads.
// It records the exact would-be cache admission policy in the approved C rule.
type RebuildCandidateShadow struct {
	Positions                 uint64          `json:"positions"`
	Duplicates                uint64          `json:"duplicates"`
	EligibleHits              uint64          `json:"eligible_hits"`
	AdmittedEntries           uint64          `json:"admitted_entries"`
	AdmittedBytes             uint64          `json:"admitted_bytes"`
	CapExcluded               uint64          `json:"cap_excluded_positions"`
	PeakEntries               int             `json:"peak_page_entries"`
	PeakBytes                 int             `json:"peak_page_bytes"`
	MeasuredFrames            uint64          `json:"measured_frames"`
	ReusableFrames            uint64          `json:"reusable_frames"`
	MeasuredFrameNS           int64           `json:"measured_frame_ns"`
	ReusableFrameNS           int64           `json:"reusable_frame_ns"`
	seen                      map[string]bool // true only when a complete validated stream was admitted
	seenBytes, entries, bytes int
}

func diagnosticRequestIdentity(req store_pebble.LinkRequest) string {
	b := []byte{byte(req.Kind), 0}
	if req.AllRepos {
		b[1] = 1
	}
	for _, s := range []string{req.Key, req.RepoPrefix} {
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	b = binary.AppendUvarint(b, uint64(len(req.Languages)))
	for _, s := range req.Languages {
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	return string(b)
}

func diagnosticLive(req store_pebble.LinkRequest) bool {
	return req.Kind == store_pebble.LinkName && req.AllRepos
}

// Decide hits at dispatch, not when a prior position in this same frame
// completes. Immutable requests share the one actual P0 child frame.
func (c *RebuildCandidateShadow) begin(requests []store_pebble.LinkRequest) ([]string, bool, error) {
	if c.seen == nil {
		c.seen = make(map[string]bool)
	}
	keys := make([]string, len(requests))
	allHit, immutable := true, false
	for i, req := range requests {
		key := diagnosticRequestIdentity(req)
		keys[i] = key
		c.Positions++
		hit, seen := c.seen[key]
		if seen {
			c.Duplicates++
		} else {
			if len(c.seen) == shadowSeenEntryCap || len(key)+64 > shadowSeenByteCap-c.seenBytes {
				return nil, false, errors.New("C shadow distinct request receipt exceeds bound")
			}
			c.seen[key] = false
			c.seenBytes += len(key) + 64
		}
		if hit {
			c.EligibleHits++
		}
		if !diagnosticLive(req) {
			immutable = true
			allHit = allHit && hit
		}
	}
	return keys, immutable && allHit, nil
}

func (c *RebuildCandidateShadow) finish(requests []store_pebble.LinkRequest, keys []string, allHit bool, obs store_pebble.CandidatePageObservation) {
	if obs.FrameNS > 0 {
		c.MeasuredFrames++
		c.MeasuredFrameNS += obs.FrameNS
		if allHit {
			c.ReusableFrames++
			c.ReusableFrameNS += obs.FrameNS
		}
	}
	// All streams become validated at the end of the serial call. Tie order:
	// the existing child frame dispatch (immutable positions) then live visits.
	for _, live := range []bool{false, true} {
		for i, req := range requests {
			if diagnosticLive(req) != live || c.seen[keys[i]] {
				continue
			}
			// Store the complete result encoding, including 16 charged bytes per
			// record; the key and 128 bytes of per-entry overhead (misses too).
			charge := uint64(len(keys[i])+128) + obs.PositionBytes[i]
			if c.entries == shadowEntryCap || charge > uint64(shadowByteCap-c.bytes) {
				c.CapExcluded++
				continue
			}
			c.seen[keys[i]] = true
			c.entries++
			c.bytes += int(charge)
			c.AdmittedEntries++
			c.AdmittedBytes += charge
			c.PeakEntries = max(c.PeakEntries, c.entries)
			c.PeakBytes = max(c.PeakBytes, c.bytes)
		}
	}
}

func (c *RebuildCandidateShadow) resetPage() {
	if c == nil {
		return
	}
	clear(c.seen)
	c.seenBytes, c.entries, c.bytes = 0, 0, 0
}
