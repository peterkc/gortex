// Package rebuildfallbackaudit is a disposable test overlay. It never changes
// a Product choice, and does not observe writes or surviving publication rows.
package rebuildfallbackaudit

import (
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

type Tier string

const (
	V1  Tier = "V1"
	V2  Tier = "V2"
	V3  Tier = "V3"
	V4  Tier = "V4"
	V5  Tier = "V5"
	V6  Tier = "V6"
	V7  Tier = "V7"
	V8  Tier = "V8"
	V10 Tier = "V10"
)

var tiers = [...]Tier{V1, V2, V3, V4, V5, V6, V7, V8, V10}

type EdgeSite struct {
	From, Kind, To, FilePath string
	Line                     int
}

type FieldSite struct {
	Repo, FilePath, SymbolID, Name, ContractID, Field, TypeID string
}

type Decision struct {
	Tier          Tier
	Branch        string
	Before, After EdgeSite
	Field         FieldSite
}

type Report struct {
	Counts    map[Tier]uint64
	Completed map[Tier]bool
	Invalid   map[Tier]bool
	Finished  bool
}

// Qualified checks observer coverage, not the separate build or publication
// receipt. A completed zero is different from an unobserved tier.
func (r Report) Qualified() bool {
	reason, _ := r.coverageRefusal()
	return reason == ""
}

func (r Report) coverageRefusal() (string, Tier) {
	if !r.Finished {
		return "not_finished", ""
	}
	for _, tier := range tiers {
		if r.Invalid[tier] {
			return "invalid_tier", tier
		}
		if _, seen := r.Counts[tier]; !seen || !r.Completed[tier] {
			return "incomplete_tier", tier
		}
	}
	return "", ""
}

func emptyReport() Report {
	return Report{Counts: make(map[Tier]uint64), Completed: make(map[Tier]bool), Invalid: make(map[Tier]bool)}
}

type Observer struct {
	mu      sync.Mutex
	report  Report
	consume func(Decision)
	exact   *exactLineage
}

var active atomic.Pointer[Observer]

// Start scopes one observer to a test process or one isolated build. Tests
// using an observer must not run in parallel with other chooser fixtures.
func Start(consume func(Decision)) *Observer { return start(consume, nil) }

func start(consume func(Decision), exact *exactLineage) *Observer {
	o := &Observer{
		report:  emptyReport(),
		consume: consume,
		exact:   exact,
	}
	for _, t := range tiers {
		o.report.Counts[t] = 0
	}
	if !active.CompareAndSwap(nil, o) {
		panic("a fallback audit observer is already active")
	}
	return o
}

func Enabled() bool { return active.Load() != nil }

// Stop is called after chooser work joins. Return a snapshot so the caller
// cannot mutate the collector, and allow test cleanup to call Stop again.
func (o *Observer) Stop() Report {
	active.CompareAndSwap(o, nil)
	o.mu.Lock()
	defer o.mu.Unlock()
	r := emptyReport()
	for _, t := range tiers {
		r.Counts[t], r.Completed[t] = o.report.Counts[t], o.report.Completed[t]
		if o.report.Invalid[t] {
			r.Invalid[t] = true
		}
	}
	r.Finished = o.report.Finished
	return r
}

func Complete(t Tier) {
	if o := active.Load(); o != nil {
		o.mu.Lock()
		o.report.Completed[t] = true
		o.mu.Unlock()
	}
}

// Finish records success of the whole worker build, including the final
// Search-stage acknowledgment. Completing individual tiers cannot replace it.
func Finish() {
	if o := active.Load(); o != nil {
		o.mu.Lock()
		o.report.Finished = true
		o.mu.Unlock()
	}
}

// Invalidate is for missing observer evidence, not a Product refusal.
func Invalidate(t Tier) {
	if o := active.Load(); o != nil {
		o.mu.Lock()
		o.report.Invalid[t] = true
		if o.exact != nil {
			o.rememberFailure("invalid_tier", SiteExplicitInvalidate, WriterObserver, t, tierProvenance(t))
		}
		o.mu.Unlock()
	}
}

func edgeSite(e *graph.Edge) EdgeSite {
	return EdgeSite{From: e.From, Kind: string(e.Kind), To: e.To, FilePath: e.FilePath, Line: e.Line}
}

func ObserveEdge(t Tier, branch string, before, after *graph.Edge) {
	if o := active.Load(); o != nil {
		o.record(Decision{Tier: t, Branch: branch, Before: edgeSite(before), After: edgeSite(after)})
	}
}

func ObserveField(branch string, field FieldSite) {
	if o := active.Load(); o != nil {
		o.record(Decision{Tier: V7, Branch: branch, Field: field})
	}
}

func (o *Observer) record(d Decision) {
	o.mu.Lock()
	o.report.Counts[d.Tier]++
	if o.exact != nil && d.Tier != V7 {
		o.rememberProposal(d)
	}
	o.mu.Unlock()
	if o.consume != nil {
		o.consume(d)
	}
}
