// Disposable Native guard evidence for the R53 NestJS minicorpus.
package graph

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

const (
	r53NativeGuardPath     = "bench/fixtures/di/nestjs/src/auth/auth.service.ts"
	r53NativeGuardMaxRows  = 128
	r53NativeGuardMaxBytes = 128 << 10
	r53NativeGuardMaxRow   = 16 << 10
)

var r53NativeGuardActive atomic.Pointer[R53NativeGuardTrace]

// R53NativeGuardTrace is enabled only by the serial Native fixture arms.
type R53NativeGuardTrace struct {
	mu     sync.Mutex
	rows   []json.RawMessage
	bytes  int
	err    error
	closed bool
}

func R53StartNativeGuardTrace() (*R53NativeGuardTrace, error) {
	trace := &R53NativeGuardTrace{rows: []json.RawMessage{}}
	if !r53NativeGuardActive.CompareAndSwap(nil, trace) {
		return nil, errors.New("R53 Native guard: capture already active")
	}
	return trace, nil
}

// Close discards unfinished evidence, including on fixture failure.
func (t *R53NativeGuardTrace) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.rows = nil
	r53NativeGuardActive.CompareAndSwap(t, nil)
}

// Finish returns immutable JSON once, after the native indexer has joined.
func (t *R53NativeGuardTrace) Finish() ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("R53 Native guard: capture closed")
	}
	t.closed = true
	r53NativeGuardActive.CompareAndSwap(t, nil)
	rows := t.rows
	t.rows = nil
	if t.err != nil {
		return nil, t.err
	}
	data, err := json.Marshal(struct {
		Schema string            `json:"schema"`
		Rows   []json.RawMessage `json:"rows"`
	}{"w3-r53-native-guard-trace/v1", rows})
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// A spool error can leave missing guard decisions. Do not publish partial evidence.
func R53FailNativeGuardTrace(err error) {
	if t := r53NativeGuardActive.Load(); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if !t.closed && t.err == nil {
			t.err = fmt.Errorf("R53 Native guard spool: %w", err)
		}
	}
}

// R53RecordNativeGuardTrace serializes immediately. R51Edge includes typed
// metadata and exact confidence bits, but its Meta map is live until encoded.
func R53RecordNativeGuardTrace(stage, decision, reason, oldTo string, oldKind EdgeKind, newTo string, edge *Edge) {
	t := r53NativeGuardActive.Load()
	if t == nil || edge == nil || edge.FilePath != r53NativeGuardPath || (edge.Line != 17 && edge.Line != 9) {
		return
	}
	if edge.Kind != EdgeCalls && edge.Kind != EdgeReferences && oldKind != EdgeCalls && oldKind != EdgeReferences {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.err != nil {
		return
	}
	if len(t.rows) >= r53NativeGuardMaxRows {
		t.err = errors.New("R53 Native guard: row limit exceeded")
		return
	}
	row, err := json.Marshal(struct {
		Stage     string   `json:"stage"`
		Decision  string   `json:"decision"`
		Reason    string   `json:"reason"`
		OldTo     string   `json:"old_to"`
		OldKind   EdgeKind `json:"old_kind"`
		NewTo     string   `json:"new_to"`
		Candidate any      `json:"candidate"`
	}{stage, decision, reason, oldTo, oldKind, newTo, R51Edge(edge)})
	if err != nil {
		t.err = fmt.Errorf("R53 Native guard: encode candidate: %w", err)
		return
	}
	if len(row) > r53NativeGuardMaxRow || t.bytes+len(row)+1 > r53NativeGuardMaxBytes {
		t.err = errors.New("R53 Native guard: byte limit exceeded")
		return
	}
	t.rows = append(t.rows, row)
	t.bytes += len(row) + 1
}
