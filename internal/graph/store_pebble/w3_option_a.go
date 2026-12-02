// FR47 disposable Product instrumentation. Never copy to Product source.
package store_pebble

import "os"

const (
	W3OptionACandidateBytes = 286721
	W3OptionAReceiverBytes  = 1 << 20
)

func W3OptionAActive() bool {
	return os.Getenv("W3_PRODUCT_CHILD") == "1"
}

func W3OptionACandidateThreshold(normal int) int {
	if normal == 1 && W3OptionAActive() {
		return W3OptionACandidateBytes
	}
	return normal
}

type W3OptionACandidateStats struct {
	ThresholdBytes              int `json:"effective_threshold_bytes"`
	MaxRequests                  int `json:"max_requests"`
	MaxRequestWireBytes          int `json:"max_request_wire_bytes"`
	MaxResultRows                int `json:"max_result_rows"`
	MaxResultBytes               int `json:"max_result_bytes"`
	MaxRecordBytes               int `json:"max_record_bytes"`
	MaxLogicalRuns               int `json:"max_logical_runs"`
	ObservedThresholdBytes       int `json:"observed_threshold_bytes"`
	ThresholdMismatch            bool `json:"threshold_mismatch"`
	MaxChargedPageBytes          int `json:"max_charged_page_bytes"`
	MaxPageResultBytes           int `json:"max_page_result_bytes"`
	MaxPageResultRows            int `json:"max_page_result_rows"`
	LogicalRunUpperBoundAtMax    int `json:"logical_run_upper_bound_at_max"`
	Pages                        int `json:"pages"`
	PagesAboveThreshold          int `json:"pages_above_threshold"`
	PhysicalSpillBytes           int `json:"physical_spill_bytes"`
}

// One isolated child runs the serial coordinator and emits one final receipt.
var w3OptionAPages W3OptionACandidateStats

func w3OptionAObserveCandidatePage(spill int, result CandidatePageStats) {
	if !W3OptionAActive() {
		return
	}
	s := &w3OptionAPages
	if s.Pages > 0 && s.ObservedThresholdBytes != spill {
		s.ThresholdMismatch = true
	}
	s.ObservedThresholdBytes = spill
	s.Pages++
	charged := result.ResultBytes + 48*result.ResultRows
	if charged > spill {
		s.PagesAboveThreshold++
	}
	if charged > s.MaxChargedPageBytes {
		s.MaxChargedPageBytes, s.MaxPageResultRows = charged, result.ResultRows
		s.MaxPageResultBytes = result.ResultBytes
		// Same conservative bound used by the actual page guard. At this
		// threshold no exact H98 replay runs, and V3 writes no page SSTs.
		s.LogicalRunUpperBoundAtMax = min(result.ResultRows, 2*charged/spill+1)
	}
}

func W3OptionACandidateReceipt(selector int) W3OptionACandidateStats {
	s := w3OptionAPages
	s.ThresholdBytes = W3OptionACandidateThreshold(selector)
	s.MaxRequests, s.MaxRequestWireBytes = LinkPageRequests, linkFrameBytes
	s.MaxResultRows, s.MaxResultBytes = linkResultRows, linkResultBytes
	s.MaxRecordBytes, s.MaxLogicalRuns = linkRecordBytes, goldFileCap
	return s
}
