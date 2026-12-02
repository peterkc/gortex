// Disposable Native candidate evidence for the R53 NestJS replay.
package graph

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

const (
	r53CandidateMaxRows  = 1024
	r53CandidateMaxBytes = 128 << 10
	r53CandidateMaxRow   = 16 << 10
)

var r53CandidateActive atomic.Pointer[R53NativeCandidateTrace]

type R53NativeCandidateTrace struct {
	mu sync.Mutex
	rows []json.RawMessage
	bytes int
	err error
	closed bool
	attempt int
	seen9, seen17 bool
}

type r53CandidateSite struct {
	File string `json:"file_path"`
	From string `json:"from"`
	Kind EdgeKind `json:"kind"`
	Line int `json:"line"`
}

func r53SelectedCandidate(e *Edge) bool {
	if e == nil || e.FilePath != r53NativeGuardPath || e.Kind != EdgeCalls {
		return false
	}
	return (e.Line == 9 && e.From == r53NativeGuardPath+"::AuthService.validate") ||
		(e.Line == 17 && e.From == r53NativeGuardPath+"::AuthService.issueToken")
}

func R53StartNativeCandidateTrace() (*R53NativeCandidateTrace, error) {
	t := &R53NativeCandidateTrace{rows: []json.RawMessage{}}
	if !r53CandidateActive.CompareAndSwap(nil, t) {
		return nil, errors.New("R53 Native candidate: capture already active")
	}
	return t, nil
}

func (t *R53NativeCandidateTrace) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.rows = nil
	r53CandidateActive.CompareAndSwap(t, nil)
}

func (t *R53NativeCandidateTrace) Finish() ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("R53 Native candidate: capture closed")
	}
	t.closed = true
	r53CandidateActive.CompareAndSwap(t, nil)
	rows := t.rows
	t.rows = nil
	if t.err != nil {
		return nil, t.err
	}
	if !t.seen9 || !t.seen17 {
		return nil, fmt.Errorf("R53 Native candidate: missing completed method observation (9=%t 17=%t)", t.seen9, t.seen17)
	}
	data, err := json.Marshal(struct {
		Schema string `json:"schema"`
		Rows []json.RawMessage `json:"rows"`
	}{"w3-r53-native-candidate-trace/v1", rows})
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

type R53NativeCandidateProbe struct {
	trace *R53NativeCandidateTrace
	site r53CandidateSite
	attempt int
}

// Begin allocates an attempt ID only for the two immutable call identities.
func R53BeginNativeCandidate(e *Edge) *R53NativeCandidateProbe {
	t := r53CandidateActive.Load()
	if t == nil || !r53SelectedCandidate(e) {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.err != nil {
		return nil
	}
	t.attempt++
	return &R53NativeCandidateProbe{t, r53CandidateSite{e.FilePath, e.From, e.Kind, e.Line}, t.attempt}
}

func (t *R53NativeCandidateTrace) record(site *r53CandidateSite, attempt int, event string, operands any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.err != nil {
		return
	}
	if len(t.rows) >= r53CandidateMaxRows {
		t.err = errors.New("R53 Native candidate: row limit exceeded")
		return
	}
	row, err := json.Marshal(struct {
		Site *r53CandidateSite `json:"site,omitempty"`
		Attempt int `json:"attempt,omitempty"`
		Event string `json:"event"`
		Operands any `json:"operands"`
	}{site, attempt, event, operands})
	if err != nil {
		t.err = fmt.Errorf("R53 Native candidate: encode %s: %w", event, err)
		return
	}
	if len(row) > r53CandidateMaxRow || t.bytes+len(row)+1 > r53CandidateMaxBytes {
		t.err = errors.New("R53 Native candidate: byte limit exceeded")
		return
	}
	t.rows = append(t.rows, row)
	t.bytes += len(row)+1
	if event == "method_end" && site != nil && attempt != 0 {
		t.seen9 = t.seen9 || site.Line == 9
		t.seen17 = t.seen17 || site.Line == 17
	}
}

func (p *R53NativeCandidateProbe) Record(event string, operands any) {
	if p != nil {
		p.trace.record(&p.site, p.attempt, event, operands)
	}
}

// Test returns the already evaluated condition unchanged. An absent event is
// not a false result: Go's original short-circuit order controls evaluation.
func (p *R53NativeCandidateProbe) Test(event string, result bool, operands ...any) bool {
	if p != nil {
		p.Record(event, struct {
			Result bool `json:"result"`
			Inputs []any `json:"inputs"`
		}{result, operands})
	}
	return result
}

func (p *R53NativeCandidateProbe) Equal(event, key, left, right string) bool {
	return p.Test(event, left == right, key, left, right)
}

// List consumes an already returned candidate slice, never a new lookup.
// Serialize each key in exact order, including repeated keys.
func (p *R53NativeCandidateProbe) List(event string, nodes []*Node) {
	if p == nil {
		return
	}
	if len(nodes) > r53CandidateMaxRows {
		p.trace.mu.Lock()
		defer p.trace.mu.Unlock()
		if !p.trace.closed && p.trace.err == nil {
			p.trace.err = errors.New("R53 Native candidate: candidate list limit exceeded")
		}
		return
	}
	keys := make([]string, 0, len(nodes))
	for _, n := range nodes {
		keys = append(keys, n.ID)
	}
	p.Record(event, keys)
}

// File events are shared inputs, not per-call outcomes. File identity is
// included only for the exact selected source.
func R53NativeCandidateFile(file, event string, operands ...any) {
	if t := r53CandidateActive.Load(); t != nil && file == r53NativeGuardPath {
		t.record(nil, 0, event, struct {
			File string `json:"file_path"`
			Inputs []any `json:"inputs"`
		}{file, operands})
	}
}

// Guard events carry actual job identity, not a speculative method attempt ID.
func R53NativeCandidateGuard(e *Edge, event string, operands ...any) {
	if t := r53CandidateActive.Load(); t != nil && r53SelectedCandidate(e) {
		site := r53CandidateSite{e.FilePath, e.From, e.Kind, e.Line}
		t.record(&site, 0, event, operands)
	}
}

func R53CandidateNodeKey(n *Node) any {
	if n == nil {
		return nil
	}
	return n.ID
}

func R53CandidateNodePlacement(n *Node) any {
	if n == nil {
		return nil
	}
	return struct {
		Key string `json:"key"`
		File string `json:"file_path"`
		Kind NodeKind `json:"kind"`
		Language string `json:"language"`
	}{n.ID, n.FilePath, n.Kind, n.Language}
}

func R53NativeCandidateGuardLookup(e *Edge, oldTo, targetID, origin, callerFile string, caller, target *Node) {
	if t := r53CandidateActive.Load(); t != nil && r53SelectedCandidate(e) {
		site := r53CandidateSite{e.FilePath, e.From, e.Kind, e.Line}
		t.record(&site, 0, "guard_lookup", []any{oldTo, targetID, origin, callerFile, R53CandidateNodePlacement(caller), R53CandidateNodePlacement(target)})
	}
}
