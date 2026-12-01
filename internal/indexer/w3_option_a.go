// Disposable calibration only. This receipt is not Product output.
package indexer

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const w3OptionAReceiptEnv = "W3_R51_OPTION_A_RECEIPT"

type w3OptionAReceiver struct {
	ThresholdBytes uint64 `json:"effective_threshold_bytes"`
	ChargedBytes   uint64 `json:"charged_input_bytes"` // max among sorts with pre-drain spill
	MaxChargedBytes uint64 `json:"max_charged_sort_bytes"`
	SpillBytes     uint64 `json:"physical_spill_bytes"`
}

type w3OptionAReceipt struct {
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
		"v3_candidate_page": store_pebble.W3OptionACandidateBytes,
		"receiver_mutation_sort": store_pebble.W3OptionAReceiverBytes,
	}
}

func w3OptionAValidate(r w3OptionAReceipt) error {
	want := w3OptionAStageThresholds(1)
	if len(r.StageThresholds) != len(want) {
		return fmt.Errorf("STOP Option A: missing stage threshold inventory")
	}
	for stage, threshold := range want {
		if r.StageThresholds[stage] != threshold {
			return fmt.Errorf("STOP Option A: wrong threshold for %s", stage)
		}
	}
	c := r.Candidate
	if c.ThresholdBytes != store_pebble.W3OptionACandidateBytes ||
		c.MaxRequests != 4096 || c.MaxRequestWireBytes != 2<<20 ||
		c.MaxResultRows != 1<<18 || c.MaxResultBytes != 128<<20 ||
		c.MaxRecordBytes != 16<<20 || c.MaxLogicalRuns != 1024 ||
		c.PhysicalSpillBytes != 0 || c.PagesAboveThreshold < 1 ||
		c.Pages < c.PagesAboveThreshold ||
		c.MaxChargedPageBytes <= c.ThresholdBytes ||
		c.MaxPageResultRows < 1 || c.MaxPageResultRows > c.MaxResultRows ||
		c.MaxChargedPageBytes > c.MaxResultBytes+48*c.MaxPageResultRows ||
		c.LogicalRunUpperBoundAtMax != min(c.MaxPageResultRows, 2*c.MaxChargedPageBytes/c.ThresholdBytes+1) ||
		c.LogicalRunUpperBoundAtMax > c.MaxLogicalRuns {
		return fmt.Errorf("STOP Option A: missing V3 page crossing or invalid page bounds: %+v", c)
	}
	s := r.Receiver
	if s.ThresholdBytes != store_pebble.W3OptionAReceiverBytes ||
		s.ChargedBytes <= s.ThresholdBytes ||
		s.MaxChargedBytes < s.ChargedBytes || s.SpillBytes == 0 {
		return fmt.Errorf("STOP Option A: missing receiver threshold spill: %+v", s)
	}
	return nil
}

func w3OptionAWrite(selector int) error {
	if selector != 1 || !store_pebble.W3OptionAActive() {
		return nil
	}
	r := w3OptionAReceipt{w3OptionAStageThresholds(selector),
		store_pebble.W3OptionACandidateReceipt(), w3OptionAReceiverProof}
	if err := w3OptionAValidate(r); err != nil {
		return err
	}
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := os.Getenv(w3OptionAReceiptEnv)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(body, '\n'))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}
