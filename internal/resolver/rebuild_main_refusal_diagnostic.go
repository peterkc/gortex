package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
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
	Complete                                bool                                    `json:"complete"`
	Visited                                 uint64                                  `json:"visited"`   // all original rows delivered to the selector
	Selected                                uint64                                  `json:"selected"`  // exact selector output
	Processed                               uint64                                  `json:"processed"` // selected rows reached by the reducer
	Moved                                   uint64                                  `json:"moved"`     // successful page move requests committed
	Refusals                                []RebuildMainRefusal                    `json:"refusals"`
	TotalPending                            *uint64                                 `json:"total_pending"` // null until the original traversal completes
	CandidateCalls                          uint64                                  `json:"candidate_calls"`
	CandidateRequestsSubmitted              uint64                                  `json:"candidate_requests_submitted"` // includes live lookups
	CandidateRequestsSent                   uint64                                  `json:"candidate_requests_sent"`      // immutable requests fully written to a child
	ChildFramesSent                         uint64                                  `json:"child_frames_sent"`
	ChildRoundTrips                         uint64                                  `json:"child_round_trips"` // valid replies consumed by the coordinator
	ElapsedMillis                           int64                                   `json:"main_elapsed_ms"`
	TypePrimaryCalls                        uint64                                  `json:"type_primary_calls"`
	TypePrimaryPositions                    uint64                                  `json:"type_primary_positions"`
	PagesApplied                            uint64                                  `json:"pages_applied"`
	PrefixPages                             uint64                                  `json:"-"` // zero means full sweep
	PrefixSuccess                           bool                                    `json:"prefix_success"`
	OriginalSHA                             string                                  `json:"original_sha256"`
	SelectedSHA                             string                                  `json:"selected_sha256"`
	EffectsSHA                              string                                  `json:"committed_effects_sha256"`
	CandidateElapsedNS                      int64                                   `json:"candidate_elapsed_ns"`
	AdmissionCalls                          uint64                                  `json:"admission_calls"`
	AdmissionReads                          uint64                                  `json:"admission_reads"`
	AdmissionBytes                          uint64                                  `json:"admission_bytes"`
	AdmissionElapsedNS                      int64                                   `json:"admission_elapsed_ns"`
	PositionFamilies                        map[string]uint64                       `json:"position_families"`
	ShadowC                                 bool                                    `json:"-"`
	MilestoneAt                             uint64                                  `json:"-"`
	MilestoneCheck                          func(*RebuildMainPrefixMilestone) error `json:"-"`
	PrefixMilestone                         *RebuildMainPrefixMilestone             `json:"prefix_milestone,omitempty"`
	FullTrace                               bool                                    `json:"-"`
	ExpectedRefusals                        []RebuildMainRefusal                    `json:"-"`
	RefusalMismatch                         *RebuildMainRefusalMismatch             `json:"refusal_mismatch,omitempty"`
	PageTimings                             []RebuildMainPageTiming                 `json:"page_timings,omitempty"`
	lastTiming                              RebuildMainPageTiming
	TraceArm                                string                               `json:"trace_arm,omitempty"`
	TraceExpected                           []string                             `json:"-"`
	PageTraceSHA256                         []string                             `json:"page_trace_sha256,omitempty"`
	TraceMismatch                           *RebuildTraceMismatch                `json:"trace_mismatch,omitempty"`
	PartialPageTraceSHA256                  string                               `json:"partial_page_trace_sha256,omitempty"`
	V3BeforeClose                           json.RawMessage                      `json:"v3_before_close,omitempty"`
	V3AfterClose                            json.RawMessage                      `json:"v3_after_close,omitempty"`
	OtherWork                               *store_pebble.RebuildCallerPageStats `json:"caller_import_work,omitempty"`
	ApplyCalls                              uint64                               `json:"apply_calls,omitempty"`
	ApplyRows                               uint64                               `json:"apply_rows,omitempty"`
	ApplyElapsedNS                          int64                                `json:"apply_elapsed_ns,omitempty"`
	PeakSampledHeapBytes                    uint64                               `json:"peak_sampled_heap_bytes,omitempty"`
	PeakRSSBytes                            uint64                               `json:"peak_rss_bytes,omitempty"`
	PeakReducerCandidateSlotBytes           int64                                `json:"peak_reducer_candidate_slot_bytes,omitempty"`
	UnchargeableReducerSlots                uint64                               `json:"unchargeable_reducer_slot_assignments,omitempty"`
	heldCandidateBytes                      int64
	trace                                   *diagnosticPageTrace
	C                                       *RebuildCandidateShadow                `json:"c_shadow,omitempty"`
	Families                                map[string]RebuildCandidateFamilyStats `json:"candidate_families"`
	ChildSSTs                               uint64                                 `json:"child_ssts"`
	ChildSSTBytes                           uint64                                 `json:"child_sst_bytes"`
	OrderSSTs                               uint64                                 `json:"order_ssts"`
	OrderSSTBytes                           uint64                                 `json:"order_sst_bytes"`
	CandidateDirs                           uint64                                 `json:"candidate_dirs"`
	originalHash, selectedHash, effectsHash hash.Hash

	// Checkpoint may synchronously persist the borrowed report. Do not retain
	// or modify it. An error stops the sweep; no later checkpoint retries it.
	Checkpoint              func(*RebuildMainRefusalReport) error `json:"-"`
	bytes                   int
	started, lastCheckpoint time.Time
	checkpointErr           error
}

type RebuildCandidateFamilyStats struct {
	Calls         uint64 `json:"calls"`
	Positions     uint64 `json:"positions"`
	LivePositions uint64 `json:"live_positions"`
	Frames        uint64 `json:"frames"`
	Replies       uint64 `json:"replies"`
}

type RebuildMainPrefixMilestone struct {
	PagesApplied               uint64                                 `json:"pages_applied"`
	Visited                    uint64                                 `json:"visited"`
	Selected                   uint64                                 `json:"selected"`
	Processed                  uint64                                 `json:"processed"`
	Moved                      uint64                                 `json:"moved"`
	RefusalCount               int                                    `json:"refusal_count"`
	OriginalSHA                string                                 `json:"original_sha256"`
	SelectedSHA                string                                 `json:"selected_sha256"`
	EffectsSHA                 string                                 `json:"committed_effects_sha256"`
	RefusalsSHA                string                                 `json:"refusals_sha256"`
	ElapsedMillis              int64                                  `json:"main_elapsed_ms"`
	CandidateCalls             uint64                                 `json:"candidate_calls"`
	CandidateRequestsSubmitted uint64                                 `json:"candidate_requests_submitted"`
	CandidateRequestsSent      uint64                                 `json:"candidate_requests_sent"`
	ChildFramesSent            uint64                                 `json:"child_frames_sent"`
	ChildRoundTrips            uint64                                 `json:"child_round_trips"`
	CandidateElapsedNS         int64                                  `json:"candidate_elapsed_ns"`
	AdmissionCalls             uint64                                 `json:"admission_calls"`
	AdmissionReads             uint64                                 `json:"admission_reads"`
	AdmissionBytes             uint64                                 `json:"admission_bytes"`
	AdmissionElapsedNS         int64                                  `json:"admission_elapsed_ns"`
	ChildSSTs                  uint64                                 `json:"child_ssts"`
	ChildSSTBytes              uint64                                 `json:"child_sst_bytes"`
	OrderSSTs                  uint64                                 `json:"order_ssts"`
	OrderSSTBytes              uint64                                 `json:"order_sst_bytes"`
	CandidateDirs              uint64                                 `json:"candidate_dirs"`
	Families                   map[string]RebuildCandidateFamilyStats `json:"candidate_families"`
	PositionFamilies           map[string]uint64                      `json:"position_families"`
}

func (r *RebuildMainRefusalReport) recordMilestone() error {
	r.updateDigests()
	refusals := sha256.New()
	for _, refusal := range r.Refusals {
		if err := diagnosticHashRecord(refusals, refusal); err != nil {
			return err
		}
	}
	p := &RebuildMainPrefixMilestone{
		PagesApplied: r.PagesApplied, Visited: r.Visited, Selected: r.Selected, Processed: r.Processed, Moved: r.Moved, RefusalCount: len(r.Refusals),
		OriginalSHA: r.OriginalSHA, SelectedSHA: r.SelectedSHA, EffectsSHA: r.EffectsSHA, RefusalsSHA: fmt.Sprintf("%x", refusals.Sum(nil)), ElapsedMillis: time.Since(r.started).Milliseconds(),
		CandidateCalls: r.CandidateCalls, CandidateRequestsSubmitted: r.CandidateRequestsSubmitted, CandidateRequestsSent: r.CandidateRequestsSent,
		ChildFramesSent: r.ChildFramesSent, ChildRoundTrips: r.ChildRoundTrips, CandidateElapsedNS: r.CandidateElapsedNS,
		AdmissionCalls: r.AdmissionCalls, AdmissionReads: r.AdmissionReads, AdmissionBytes: r.AdmissionBytes, AdmissionElapsedNS: r.AdmissionElapsedNS,
		ChildSSTs: r.ChildSSTs, ChildSSTBytes: r.ChildSSTBytes, OrderSSTs: r.OrderSSTs, OrderSSTBytes: r.OrderSSTBytes, CandidateDirs: r.CandidateDirs,
		Families: maps.Clone(r.Families), PositionFamilies: maps.Clone(r.PositionFamilies),
	}
	r.PrefixMilestone = p
	if err := r.checkpoint(true); err != nil {
		return err
	}
	if r.MilestoneCheck != nil {
		return r.MilestoneCheck(p)
	}
	return nil
}

func (r *RebuildMainRefusalReport) prefixReached() bool {
	return r != nil && r.PrefixPages != 0 && r.PagesApplied == r.PrefixPages
}

func (r *RebuildMainRefusalReport) pageApplied() error {
	if r == nil {
		return nil
	}
	// Include even an empty selected original page in the trace.
	r.pageTrace()
	r.PagesApplied++
	r.C.resetPage()
	if err := r.finishPageTrace(); err != nil {
		return errors.Join(err, r.checkpoint(true))
	}
	if r.MilestoneAt != 0 && r.PagesApplied == r.MilestoneAt {
		return r.recordMilestone()
	}
	return r.checkpoint(r.prefixReached())
}

// Each item is the entire JSON record, with a length prefix to avoid
// ambiguous concatenation. JSON sorts string map keys deterministically.
func diagnosticHashRecord(h hash.Hash, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(data))))
	h.Write(data)
	return nil
}

func (r *RebuildMainRefusalReport) recordRows(h hash.Hash, rows []*graph.Edge) error {
	// Frame the original page geometry as well as its ordered rows.
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(rows))))
	for _, e := range rows {
		if err := diagnosticHashRecord(h, e); err != nil {
			return err
		}
	}
	return nil
}

func (r *RebuildMainRefusalReport) recordMoves(moves []graph.EdgeReindex) error {
	r.Moved += uint64(len(moves)) // the complete page has already applied
	for _, move := range moves {
		if err := diagnosticHashRecord(r.effectsHash, move); err != nil {
			return err
		}
	}
	return nil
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
	r.updateDigests()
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
	if r.FullTrace {
		i := len(r.Refusals) - 1
		if i >= len(r.ExpectedRefusals) || r.ExpectedRefusals[i] != row {
			mismatch := &RebuildMainRefusalMismatch{Ordinal: i + 1, Actual: &row}
			if i < len(r.ExpectedRefusals) {
				mismatch.Expected = &r.ExpectedRefusals[i]
			}
			r.RefusalMismatch = mismatch
			return errors.Join(fmt.Errorf("full v3 refusal differs at ordinal %d", i+1), r.checkpoint(true))
		}
	}
	return r.checkpoint(len(r.Refusals) == 1)
}

func (r *RebuildMainRefusalReport) updateDigests() {
	if r.originalHash == nil {
		return
	}
	r.OriginalSHA = fmt.Sprintf("%x", r.originalHash.Sum(nil))
	r.SelectedSHA = fmt.Sprintf("%x", r.selectedHash.Sum(nil))
	r.EffectsSHA = fmt.Sprintf("%x", r.effectsHash.Sum(nil))
}

// RunRebuildMainRefusalDiagnostic uses the canonical page visitor and reducer.
// It never applies the deferred source repoints, guard or main tails, even on
// a clean sweep. A hard error (including cleanup) leaves Complete false.
func RunRebuildMainRefusalDiagnostic(ctx context.Context, build *store_pebble.BuildStore, opts store_pebble.RebuildLinkOptions, in RebuildMainInputs, report *RebuildMainRefusalReport) (err error) {
	if report == nil || in.SelectCallers == nil {
		return errors.New("main diagnostic requires a report and receipt selector")
	}
	*report = RebuildMainRefusalReport{Checkpoint: report.Checkpoint, PrefixPages: report.PrefixPages, ShadowC: report.ShadowC, MilestoneAt: report.MilestoneAt, MilestoneCheck: report.MilestoneCheck, TraceArm: report.TraceArm, TraceExpected: report.TraceExpected, FullTrace: report.FullTrace, ExpectedRefusals: report.ExpectedRefusals, started: time.Now(),
		originalHash: sha256.New(), selectedHash: sha256.New(), effectsHash: sha256.New(), Families: make(map[string]RebuildCandidateFamilyStats), PositionFamilies: make(map[string]uint64)}
	if report.TraceArm != "" {
		report.OtherWork = &store_pebble.RebuildCallerPageStats{}
		report.sampleTraceMemory()
	}
	if report.ShadowC {
		report.C = &RebuildCandidateShadow{}
	}
	if report.ShadowC || report.FullTrace {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 75*time.Minute)
		defer cancel()
	}
	defer func() {
		if report.trace != nil {
			report.PartialPageTraceSHA256 = report.trace.digest()
		}
		report.sampleTraceMemory()
		report.ElapsedMillis = time.Since(report.started).Milliseconds()
		report.updateDigests()
		if report.checkpointErr != nil { // the failed writer already stopped the sweep
			return
		}
		if checkpointErr := report.checkpoint(true); checkpointErr != nil {
			report.Complete = false
			report.PrefixSuccess = false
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
	if report.PrefixPages != 0 {
		if !report.prefixReached() {
			return errors.New("main diagnostic did not reach requested original prefix")
		}
		if report.TraceArm != "" && (uint64(len(report.PageTraceSHA256)) != report.PrefixPages || report.TraceArm != "reference" && len(report.PageTraceSHA256) != len(report.TraceExpected)) {
			return errors.New("main diagnostic trace page count differs")
		}
		report.PrefixSuccess = true
		return nil
	}
	if report.MilestoneAt != 0 && report.PrefixMilestone == nil {
		return errors.New("main diagnostic did not reach required original-page milestone")
	}
	if report.FullTrace {
		if len(report.PageTraceSHA256) != len(report.TraceExpected) || uint64(len(report.PageTimings)) != report.PagesApplied {
			return errors.New("full v3 trace or timing page count differs")
		}
		if len(report.Refusals) != len(report.ExpectedRefusals) {
			i := len(report.Refusals)
			report.RefusalMismatch = &RebuildMainRefusalMismatch{Ordinal: i + 1}
			if i < len(report.ExpectedRefusals) {
				report.RefusalMismatch.Expected = &report.ExpectedRefusals[i]
			}
			return fmt.Errorf("full v3 refusal count differs: got %d want %d", i, len(report.ExpectedRefusals))
		}
	}
	// The filtered snapshot has no stored exact pending count. The single
	// original sweep is the count; don't enumerate every edge a second time.
	total := report.Visited
	report.TotalPending = &total
	report.Complete = true
	return nil
}
