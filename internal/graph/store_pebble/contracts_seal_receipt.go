package store_pebble

import (
	"context"

	"github.com/cockroachdb/pebble/v2/sstable"
)

// ContractsSealCut describes checked charge and live SST handles at one cut.
// Receipt is present only at exit. The observer runs on the build goroutine
// and must not call the store.
type ContractsSealCut struct {
	Name                           string
	UsedBytes, PeakBytes, CapBytes uint64
	Writers, Iterators             uint64
	Receipt                        *ContractsSealReceipt
	Decode                         *ContractsSealDecode
}

type contractsSealObserverKey struct{}

// WithContractsSealObserver makes one Contracts seal observable without
// changing its limits or publication.
func WithContractsSealObserver(ctx context.Context, observe func(ContractsSealCut)) context.Context {
	return context.WithValue(ctx, contractsSealObserverKey{}, observe)
}

// ContractsSealReceipt contains aggregates from the actual saved tables.
// Predecessor groups have no Contracts writer inputs or threshold spills.
type ContractsSealReceipt struct {
	FileGraph ContractsSealSSTStats `json:"file_graph"`
	Relations ContractsSealSSTStats `json:"relations"`
	Gold      ContractsSealSSTStats `json:"gold"`
	Refs      ContractsSealSSTStats `json:"refs"`
	Diff      ContractsSealSSTStats `json:"diff"`
}

// ContractsSealSSTStats reports per-family counts and byte measurements.
type ContractsSealSSTStats struct {
	Tables           uint64 `json:"tables"`
	Rows             uint64 `json:"rows"`
	Deletes          uint64 `json:"deletes"`
	ThresholdRuns    uint64 `json:"threshold_runs"`
	MaxKeyBytes      uint64 `json:"max_key_bytes"`
	MaxRowBytes      uint64 `json:"max_row_bytes"`
	MaxTableKeyBytes uint64 `json:"max_table_key_bytes"`
	IndexBytes       uint64 `json:"index_bytes"`
	MaxIndexBytes    uint64 `json:"max_index_bytes"`

	// MaxRawChargeBytes is the maximum per table of sum(key + value + 48 B).
	MaxRawChargeBytes uint64 `json:"max_raw_charge_bytes"`
}

func (s *ContractsSealSSTStats) addProperties(p *sstable.Properties, key, row uint64) {
	if s == nil {
		return
	}
	s.Tables++
	s.Rows += p.NumEntries
	s.Deletes += p.NumDeletions
	s.MaxKeyBytes = max(s.MaxKeyBytes, key)
	s.MaxRowBytes = max(s.MaxRowBytes, row)
	s.IndexBytes += p.IndexSize
	s.MaxIndexBytes = max(s.MaxIndexBytes, p.IndexSize)
}

// addWriter is called only after a successful Close. If metadata is
// unexpectedly unavailable, leave the table missing from the evidence rather
// than change the build outcome or claim a zero-index table.
func (s *ContractsSealSSTStats) addWriter(w *sstable.Writer, charge sealWriterCharge) {
	m, err := w.Metadata()
	if err != nil {
		return
	}
	s.addProperties(&m.Properties, charge.key, charge.row)
	s.MaxRawChargeBytes = max(s.MaxRawChargeBytes, charge.raw)
	s.MaxTableKeyBytes = max(s.MaxTableKeyBytes, charge.keys)
}
