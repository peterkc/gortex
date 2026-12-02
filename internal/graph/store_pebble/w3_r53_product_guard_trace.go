// Disposable Product guard evidence for the R53 NestJS minicorpus.
package store_pebble

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

const (
	W3R53ProductGuardFile     = "r53-product-guard-trace.json"
	W3R53ProductGuardMaxBytes = 128 << 10
	w3R53ProductGuardMaxRows  = 128
	w3R53ProductGuardMaxRow   = 16 << 10
	w3R53ProductGuardPath     = "bench/fixtures/di/nestjs/src/auth/auth.service.ts"
)

var w3R53ProductGuardActive atomic.Pointer[W3R53ProductGuardTrace]

// W3R53ProductGuardTrace belongs to the serial projection child. Only its
// main resolver and the following custody walk append observations.
type W3R53ProductGuardTrace struct {
	rows       []*w3R53ProductGuardRow
	bytes      int
	err        error
	candidates w3R53ProductCandidates
}

type W3R53ProductGuardEdge struct {
	Candidate json.RawMessage `json:"candidate"`
	CandidateSHA256 string    `json:"candidate_sha256"`
}

type w3R53ProductGuardRow struct {
	Stage string    `json:"stage"`
	Decision string `json:"decision"`
	Reason string   `json:"reason"`
	OldTo string    `json:"old_to"`
	NewTo string    `json:"new_to"`
	W3R53ProductGuardEdge
	ExpectedSHA256 string `json:"expected_sha256"`
}

func W3R53StartProductGuardTrace() (*W3R53ProductGuardTrace, error) {
	t := &W3R53ProductGuardTrace{rows: []*w3R53ProductGuardRow{}, bytes: 3} // brackets and newline
	if !w3R53ProductGuardActive.CompareAndSwap(nil, t) {
		return nil, fmt.Errorf("R53 Product guard: capture already active")
	}
	return t, nil
}

func W3R53CurrentProductGuardTrace() *W3R53ProductGuardTrace {
	return w3R53ProductGuardActive.Load()
}

func (t *W3R53ProductGuardTrace) Close() {
	w3R53ProductGuardActive.CompareAndSwap(t, nil)
}

func (t *W3R53ProductGuardTrace) Finish() ([]byte, error) {
	if !w3R53ProductGuardActive.CompareAndSwap(t, nil) {
		return nil, fmt.Errorf("R53 Product guard: capture closed")
	}
	if t.err != nil {
		return nil, t.err
	}
	for _, row := range t.rows {
		if row.Decision == "revert" && row.ExpectedSHA256 == "" {
			return nil, fmt.Errorf("R53 Product guard: incomplete revert page")
		}
	}
	return json.Marshal(t.rows)
}

func w3R53ProductGuardSelected(e *graph.Edge) bool {
	return e != nil && e.FilePath == w3R53ProductGuardPath && (e.Line == 17 || e.Line == 9) &&
		(e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeReferences)
}

// Snapshot freezes the full hydrated payload before any guard decision or
// mutation in its page.
func (t *W3R53ProductGuardTrace) Snapshot(e *graph.Edge) *W3R53ProductGuardEdge {
	if t == nil || t.err != nil || !w3R53ProductGuardSelected(e) {
		return nil
	}
	raw, err := encodeEdge(e)
	if err != nil {
		t.err = fmt.Errorf("R53 Product guard: encode edge: %w", err)
		return nil
	}
	return t.snapshot(e, raw)
}

func (t *W3R53ProductGuardTrace) snapshot(e *graph.Edge, raw []byte) *W3R53ProductGuardEdge {
	if len(raw) > w3R53ProductGuardMaxRow {
		t.err = fmt.Errorf("R53 Product guard: edge byte limit exceeded")
		return nil
	}
	data, err := json.Marshal(w3ProductEdgeValue(e))
	if err != nil {
		t.err = fmt.Errorf("R53 Product guard: encode candidate: %w", err)
		return nil
	}
	return &W3R53ProductGuardEdge{data, fmt.Sprintf("%x", sha256.Sum256(raw))}
}

func (t *W3R53ProductGuardTrace) Record(stage, decision, reason, oldTo, newTo string, before *W3R53ProductGuardEdge) *w3R53ProductGuardRow {
	if before == nil || t.err != nil {
		return nil
	}
	row := &w3R53ProductGuardRow{Stage: stage, Decision: decision, Reason: reason,
		OldTo: oldTo, NewTo: newTo, W3R53ProductGuardEdge: *before}
	var reserved int
	switch decision {
	case "keep":
		row.ExpectedSHA256 = before.CandidateSHA256
	case "revert":
		reserved = 2 * sha256.Size // filled only after the real guard page applies
	}
	data, err := json.Marshal(row)
	if err != nil {
		t.err = fmt.Errorf("R53 Product guard: encode row: %w", err)
		return nil
	}
	if len(t.rows) >= w3R53ProductGuardMaxRows || len(data)+reserved > w3R53ProductGuardMaxRow ||
		t.bytes+len(data)+reserved+1 > W3R53ProductGuardMaxBytes {
		t.err = fmt.Errorf("R53 Product guard: capture limit exceeded")
		return nil
	}
	t.rows = append(t.rows, row)
	t.bytes += len(data) + reserved + 1
	return row
}

// Revert records the branch before mutation. The callback samples the
// intended moved payload after the real store settles provenance. This does
// not prove the move won; the independent after-main row must match it.
func (t *W3R53ProductGuardTrace) Revert(oldTo, newTo string, before *W3R53ProductGuardEdge, e *graph.Edge) func() {
	row := t.Record("guard", "revert", "not_import_reachable_no_exception", oldTo, newTo, before)
	if row == nil {
		return nil
	}
	return func() {
		raw, err := encodeEdge(e)
		if err != nil {
			t.err = fmt.Errorf("R53 Product guard: encode moved edge: %w", err)
			return
		}
		row.ExpectedSHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
}

func (t *W3R53ProductGuardTrace) afterMain(e *graph.Edge, raw []byte) {
	if t == nil || t.err != nil || !w3R53ProductGuardSelected(e) {
		return
	}
	t.Record("after-main", "", "existing_private_edge_custody", "", "", t.snapshot(e, raw))
}
