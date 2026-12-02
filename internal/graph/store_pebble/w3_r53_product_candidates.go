// Disposable Product candidate evidence for the R53 NestJS minicorpus.
package store_pebble

import (
	"encoding/json"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

const (
	W3R53ProductCandidatesFile     = "r53-product-candidates.json"
	W3R53ProductCandidatesMaxBytes = 128 << 10
	w3R53ProductCandidateRows      = 256
	w3R53ProductCandidateRowBytes  = 16 << 10
)

type w3R53ProductCandidates struct {
	rows  []json.RawMessage
	bytes int
	err   error
}

// W3R53ProductCandidate ties callbacks to one selected attempt, even when
// repeated keys or several queries share a Product page.
type W3R53ProductCandidate struct {
	capture *w3R53ProductCandidates
	key     graph.EdgeIdentity
	attempt int
}

func (t *W3R53ProductGuardTrace) Candidate(key graph.EdgeIdentity, stage string, facts map[string]any) *W3R53ProductCandidate {
	if t == nil || !w3R53ProductCandidateSelected(key) || t.candidates.err != nil {
		return nil
	}
	c := &W3R53ProductCandidate{&t.candidates, key, len(t.candidates.rows) + 1}
	c.Record(stage, facts)
	return c
}

func w3R53ProductCandidateSelected(key graph.EdgeIdentity) bool {
	if key.FilePath != w3R53ProductGuardPath || key.Kind != graph.EdgeCalls {
		return false
	}
	switch key.Line {
	case 17:
		return key.From == w3R53ProductGuardPath+"::AuthService.issueToken"
	case 9:
		return key.From == w3R53ProductGuardPath+"::AuthService.validate"
	}
	return false
}

func (c *W3R53ProductCandidate) Record(stage string, facts map[string]any) {
	if c == nil {
		return
	}
	key := c.key
	c.capture.record(stage, c.attempt, []any{key.From, key.Kind, key.To, key.FilePath, key.Line}, facts)
}

func (t *w3R53ProductCandidates) record(stage string, attempt int, key []any, facts map[string]any) {
	if t.err != nil {
		return
	}
	if len(t.rows) >= w3R53ProductCandidateRows {
		t.err = fmt.Errorf("R53 Product candidates: row limit exceeded")
		return
	}
	row, err := json.Marshal(struct {
		Stage   string         `json:"stage"`
		Attempt int            `json:"attempt,omitempty"`
		Key     []any          `json:"key,omitempty"`
		Facts   map[string]any `json:"facts"`
	}{stage, attempt, key, facts})
	if err != nil {
		t.err = fmt.Errorf("R53 Product candidates: encode row: %w", err)
		return
	}
	// Leave room for array punctuation and fixture/manifest envelope fields.
	if len(row) > w3R53ProductCandidateRowBytes || t.bytes+len(row)+1 > W3R53ProductCandidatesMaxBytes-1024 {
		t.err = fmt.Errorf("R53 Product candidates: byte limit exceeded")
		return
	}
	t.rows = append(t.rows, row)
	t.bytes += len(row) + 1
}

func (t *W3R53ProductGuardTrace) CandidateClosure(hasCallers bool) {
	if t != nil {
		t.candidates.record("guard_closure_any_caller", 0, nil, map[string]any{"found": hasCallers})
	}
}

// Candidates is finalized separately so an observer overflow cannot change
// the existing guard codec records or the graph worker's branch decisions.
func (t *W3R53ProductGuardTrace) Candidates() (json.RawMessage, error) {
	if t.candidates.err != nil {
		return nil, t.candidates.err
	}
	if len(t.candidates.rows) == 0 {
		return json.RawMessage("[]"), nil
	}
	return json.Marshal(t.candidates.rows)
}
