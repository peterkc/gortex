package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Disposable evidence branch only. The report describes the original pending
// traversal with refused rows left unresolved, not the result of a repaired
// main resolver. It cannot certify a relations stage or any subsequent tail.
const (
	rebuildDiagnosticRows  = 16 << 10
	rebuildDiagnosticBytes = 16 << 20
)

type RebuildMainRefusalReport struct {
	Complete                   bool                         `json:"complete"`
	Visited                    uint64                       `json:"visited"`   // all original rows delivered to the selector
	Selected                   uint64                       `json:"selected"`  // exact selector output
	Processed                  uint64                       `json:"processed"` // selected rows reached by the reducer
	Moved                      uint64                       `json:"moved"`     // successful page move requests committed
	Refusals                   []RebuildMainRefusal         `json:"refusals"`
	TotalPending               *uint64                      `json:"total_pending"` // null until the original traversal completes
	CandidateCalls             uint64                       `json:"candidate_calls"`
	CandidateRequestsSubmitted uint64                       `json:"candidate_requests_submitted"` // includes live lookups
	CandidateRequestsSent      uint64                       `json:"candidate_requests_sent"`      // immutable requests fully written to a child
	ChildFramesSent            uint64                       `json:"child_frames_sent"`
	ChildRoundTrips            uint64                       `json:"child_round_trips"` // valid replies consumed by the coordinator
	ElapsedMillis              int64                        `json:"main_elapsed_ms"`
	TypePrimaryCalls           uint64                       `json:"type_primary_calls"`
	TypePrimaryPositions       uint64                       `json:"type_primary_positions"`
	BaselinePrefix             *RebuildMainDiagnosticPrefix `json:"baseline_prefix,omitempty"`
	PrefixAt                   uint64                       `json:"-"` // optional reached-row ordinal, before dispatch

	// Checkpoint may synchronously persist the borrowed report. Do not retain
	// or modify it. An error stops the sweep; no later checkpoint retries it.
	Checkpoint              func(*RebuildMainRefusalReport) error `json:"-"`
	bytes                   int
	started, lastCheckpoint time.Time
	checkpointErr           error
}

// RebuildMainDiagnosticPrefix is a frozen scalar observation at a requested
// reached-row ordinal, before that row's reducer runs. Type batch lookahead
// may include later positions within the same original page.
type RebuildMainDiagnosticPrefix struct {
	Visited                    uint64 `json:"visited"`
	Selected                   uint64 `json:"selected"`
	Processed                  uint64 `json:"processed"`
	Moved                      uint64 `json:"moved"`
	Refusals                   int    `json:"refusal_count"`
	CandidateCalls             uint64 `json:"candidate_calls"`
	CandidateRequestsSubmitted uint64 `json:"candidate_requests_submitted"`
	CandidateRequestsSent      uint64 `json:"candidate_requests_sent"`
	ChildFramesSent            uint64 `json:"child_frames_sent"`
	ChildRoundTrips            uint64 `json:"child_round_trips"`
	TypePrimaryCalls           uint64 `json:"type_primary_calls"`
	TypePrimaryPositions       uint64 `json:"type_primary_positions"`
	ElapsedMillis              int64  `json:"main_elapsed_ms"`
}

func (r *RebuildMainRefusalReport) recordPrefix() error {
	if r.PrefixAt == 0 || r.Processed != r.PrefixAt || r.BaselinePrefix != nil {
		return nil
	}
	r.BaselinePrefix = &RebuildMainDiagnosticPrefix{
		Visited: r.Visited, Selected: r.Selected, Processed: r.Processed, Moved: r.Moved, Refusals: len(r.Refusals),
		CandidateCalls: r.CandidateCalls, CandidateRequestsSubmitted: r.CandidateRequestsSubmitted,
		CandidateRequestsSent: r.CandidateRequestsSent, ChildFramesSent: r.ChildFramesSent, ChildRoundTrips: r.ChildRoundTrips,
		TypePrimaryCalls: r.TypePrimaryCalls, TypePrimaryPositions: r.TypePrimaryPositions,
		ElapsedMillis: time.Since(r.started).Milliseconds(),
	}
	return r.checkpoint(true)
}

func (r *RebuildMainRefusalReport) checkpoint(force bool) error {
	if r.checkpointErr != nil {
		return r.checkpointErr
	}
	if r.Checkpoint == nil {
		return nil
	}
	now := time.Now()
	if !force && now.Sub(r.lastCheckpoint) < 10*time.Second {
		return nil
	}
	r.ElapsedMillis = now.Sub(r.started).Milliseconds()
	r.checkpointErr = r.Checkpoint(r)
	r.lastCheckpoint = time.Now()
	return r.checkpointErr
}

type RebuildMainRefusal struct {
	Family string             `json:"family"`
	Key    graph.EdgeIdentity `json:"key"`
	Error  string             `json:"error"`
}

// Only a direct marker produced at an audited semantic leaf is recoverable.
// An error returned through a view, candidate stream or errors.Join is NOT
// the marker, even if it wraps one: these boundaries may have failed or reaped
// resources. Keep the original error text and identity on the normal path.
type rebuildMainDiagnosticSemantic struct{ error }

func (e *rebuildMainDiagnosticSemantic) Unwrap() error { return e.error }

func RebuildMainDiagnosticSemantic(err error) error {
	return &rebuildMainDiagnosticSemantic{err}
}

func (r *RebuildMainRefusalReport) reject(family string, edge *graph.Edge, err error) error {
	if r == nil {
		return err
	}
	if _, ok := err.(*rebuildMainDiagnosticSemantic); !ok {
		return err
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if _, joined := cause.(interface{ Unwrap() []error }); joined {
			return err
		}
	}
	key := graph.EdgeIdentityFor(edge)
	message := err.Error()
	for _, text := range [...]string{family, key.From, key.To, string(key.Kind), key.FilePath, message} {
		if !utf8.ValidString(text) {
			return errors.New("main diagnostic refusal identity is not valid UTF-8")
		}
	}
	// Cap the record before encoding as well as the aggregate actual JSON
	// bytes. The row byte bound of the pending pager remains unchanged.
	if len(r.Refusals) == rebuildDiagnosticRows || len(family)+len(key.From)+len(key.To)+len(key.Kind)+len(key.FilePath)+len(message) > rebuildDiagnosticBytes-r.bytes {
		return fmt.Errorf("%w: main diagnostic refusal report overflow", store_pebble.ErrRebuildLinkInputSize)
	}
	row := RebuildMainRefusal{Family: family, Key: key, Error: message}
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if len(data)+1 > rebuildDiagnosticBytes-r.bytes {
		return fmt.Errorf("%w: main diagnostic refusal report overflow", store_pebble.ErrRebuildLinkInputSize)
	}
	row.Key.From, row.Key.To, row.Key.FilePath = strings.Clone(key.From), strings.Clone(key.To), strings.Clone(key.FilePath)
	row.Key.Kind = graph.EdgeKind(strings.Clone(string(key.Kind)))
	r.bytes += len(data) + 1 // include delimiter
	r.Refusals = append(r.Refusals, row)
	return r.checkpoint(len(r.Refusals) == 1)
}

// RunRebuildMainRefusalDiagnostic uses the canonical page visitor and reducer.
// It never applies the deferred source repoints, guard or main tails, even on
// a clean sweep. A hard error (including cleanup) leaves Complete false.
func RunRebuildMainRefusalDiagnostic(ctx context.Context, build *store_pebble.BuildStore, opts store_pebble.RebuildLinkOptions, in RebuildMainInputs, report *RebuildMainRefusalReport) (err error) {
	if report == nil || in.SelectCallers == nil {
		return errors.New("main diagnostic requires a report and receipt selector")
	}
	*report = RebuildMainRefusalReport{Checkpoint: report.Checkpoint, PrefixAt: report.PrefixAt, started: time.Now()}
	defer func() {
		report.ElapsedMillis = time.Since(report.started).Milliseconds()
		if report.checkpointErr != nil { // the failed writer already stopped the sweep
			return
		}
		if checkpointErr := report.checkpoint(true); checkpointErr != nil {
			report.Complete = false
			err = errors.Join(err, checkpointErr)
		}
	}()
	if err := report.checkpoint(true); err != nil {
		return err
	}
	if err := runRebuildMainWithReport(ctx, build, opts, !in.SkipPlaceholderSources, in, report); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if report.Processed != report.Selected || report.Selected > report.Visited || report.Moved+uint64(len(report.Refusals)) > report.Processed {
		return errors.New("main diagnostic traversal counts disagree")
	}
	// The filtered snapshot has no stored exact pending count. The single
	// original sweep is the count; don't enumerate every edge a second time.
	total := report.Visited
	report.TotalPending = &total
	report.Complete = true
	return nil
}
