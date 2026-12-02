// FR47 disposable observation only. This receipt is not Product output.
package indexer

import (
	"os"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

type w3OptionAReceiver struct {
	ThresholdBytes  uint64 `json:"effective_threshold_bytes"`
	ChargedBytes    uint64 `json:"charged_input_bytes"` // max qualifying single sort
	MaxChargedBytes uint64 `json:"max_charged_sort_bytes"`
	SpillBytes      uint64 `json:"physical_spill_bytes"` // from that same sort
}

type w3OptionAReceipt struct {
	PID             int                                  `json:"pid"`
	SelectorBytes   int                                  `json:"selector_threshold_bytes"`
	StageThresholds map[string]int                       `json:"effective_stage_threshold_bytes"`
	Candidate       store_pebble.W3OptionACandidateStats `json:"v3_candidate_page"`
	Receiver        w3OptionAReceiver                    `json:"receiver_mutation_sort"`
}

var w3OptionAReceiverProof w3OptionAReceiver

func w3OptionAReceiverThreshold(normal int) int {
	if normal == 1 && store_pebble.W3OptionAActive() {
		return store_pebble.W3OptionAReceiverBytes
	}
	return normal
}

func w3OptionAStageThresholds(selector int) map[string]int {
	// Exact dynamic consumers on this pinned build path. At 1 B both
	// min(selector, fixed cap) sorts retain 1 B. The V3 index construction
	// uses its independent fixed cap and is not a page-spill witness.
	return map[string]int{
		"import_directory_census": selector,
		"cross_package_guard": selector,
		"placeholder_sources": selector,
		"go_builtins_placeholder_sources": selector,
		"contract_source_capture": selector,
		"temporal": selector,
		"v3_candidate_page": store_pebble.W3OptionACandidateThreshold(selector),
		"receiver_mutation_sort": store_pebble.W3OptionAReceiverBytes,
	}
}

func w3OptionAWrite(selector int) error {
	if !store_pebble.W3OptionAActive() {
		return nil
	}
	// The verifier checks both arms, including the mandatory low-arm page
	// crossing and the receiver crossing. Record even a missing crossing so
	// the verifier can distinguish it from missing instrumentation.
	return w3ProductAppend("fr47-option-a.ndjson", w3OptionAReceipt{
		PID: os.Getpid(), SelectorBytes: selector,
		StageThresholds: w3OptionAStageThresholds(selector),
		Candidate: store_pebble.W3OptionACandidateReceipt(selector),
		Receiver: w3OptionAReceiverProof,
	})
}
