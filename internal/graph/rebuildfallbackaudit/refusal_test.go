package rebuildfallbackaudit

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestExactRefusalPredicates(t *testing.T) {
	key, raw := []byte("k"), []byte("data")
	for _, tc := range []struct {
		name, reason string
		tier         Tier
		peak         int
		arrange      func(*Observer)
	}{
		{"explicit invalid first", "invalid_tier", V8, 0, func(o *Observer) { Invalidate(V8); Invalidate(V2) }},
		{"invalid at inspection", "invalid_tier", V4, 0, func(o *Observer) { o.report.Invalid[V4] = true }},
		{"unknown tier is not disclosed", "invalid_tier", "", 0, func(o *Observer) {
			done := BeginEdges()
			defer done()
			ObserveEdge(Tier("private site"), "", &graph.Edge{}, &graph.Edge{})
		}},
		{"missing completion", "incomplete_tier", V8, 0, func(o *Observer) { delete(o.report.Completed, V8) }},
		{"missing count", "incomplete_tier", V7, 0, func(o *Observer) { delete(o.report.Counts, V7) }},
		{"worker not finished", "not_finished", "", 0, func(o *Observer) { o.report.Finished = false }},
		{"turn still open", "open_proposals", "", 0, func(o *Observer) { BeginEdges() }},
		{"nested turn already closed", "open_proposals", "", 0, func(o *Observer) { outer := BeginEdges(); inner := BeginEdges(); inner(); outer(); Invalidate(V8) }},
		{"selected key missing", "unselected_key", V10, 129, func(o *Observer) { SetLink(key, raw, linkTag(V10)) }},
		{"selected key missing with two tiers", "unselected_key", "", 129, func(o *Observer) { SetLink(key, raw, linkTag(V1)|linkTag(V10)) }},
		{"duplicate published key", "duplicate_key", "", 260, func(o *Observer) {
			for _, pending := range [][]byte{[]byte("a"), []byte("b")} {
				SetLink(pending, raw, linkTag(V10))
				SelectLink(pending, key, raw)
			}
		}},
		{"field and link disagree", "digest_conflict", "", 387, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, key, raw)
			AcceptFields(key, []byte("other"), []FieldSite{{}})
		}},
		{"selection payload differs", "digest_conflict", "", 129, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, key, []byte("other"))
			Invalidate(V8)
		}},
		{"select without publication key", "unselected_key", "", 129, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, nil, raw)
		}},
		{"select same link twice", "duplicate_key", "", 130, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, key, raw)
			SelectLink(key, key, raw)
		}},
		{"select deleted link", "invalid_tier", "", 129, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SetLink(key, nil, 0)
			SelectLink(key, key, raw)
		}},
		{"duplicate proposal", "duplicate_key", V4, 160, func(o *Observer) {
			done := BeginEdges()
			defer done()
			e := &graph.Edge{}
			ObserveEdge(V4, "", e, e)
			ObserveEdge(V4, "", e, e)
		}},
		{"field key missing", "unselected_key", V7, 0, func(o *Observer) {
			AcceptFields(nil, raw, []FieldSite{{}})
		}},
		{"field payload missing", "invalid_tier", V7, 0, func(o *Observer) {
			AcceptFields(key, nil, []FieldSite{{}})
		}},
		{"duplicate field write", "duplicate_key", V7, 257, func(o *Observer) {
			AcceptFields(key, raw, []FieldSite{{}})
			AcceptFields(key, raw, []FieldSite{{}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			finishExactTest()
			tc.arrange(o)
			rows, r := o.InspectExactRows()
			require.Nil(t, rows)
			require.Equal(t, ExactDiagnostic{Reason: tc.reason, Tier: tc.tier, HighWaterBytes: tc.peak, BudgetBytes: 33554432}, r)
		})
	}
}

func TestExactRefusalBudgetPeak(t *testing.T) {
	for _, tc := range []struct {
		name               string
		accepted, rejected int
	}{
		{"at capacity", 33554432, 1}, {"below capacity", 17, 33554432},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			finishExactTest()
			require.True(t, o.chargeExact(tc.accepted, V7))
			require.False(t, o.chargeExact(tc.rejected, V7))
			Invalidate(V2)
			rows, r := o.InspectExactRows()
			require.Nil(t, rows)
			require.Equal(t, ExactDiagnostic{Reason: "budget", Tier: V7, HighWaterBytes: tc.accepted, BudgetBytes: 33554432}, r)
		})
	}
}

func TestExactRefusalPeakAcrossRefund(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	finishExactTest()
	SetLink([]byte("k"), []byte("v"), linkTag(V2)) // 129 persistent bytes
	for range 2 {
		done := BeginEdges()
		ObserveEdge(V2, "", &graph.Edge{}, &graph.Edge{})
		done() // 160 transient bytes
	}
	rows, r := o.InspectExactRows()
	require.Nil(t, rows)
	require.Equal(t, ExactDiagnostic{Reason: "unselected_key", Tier: V2, HighWaterBytes: 289, BudgetBytes: 33554432}, r)
	SelectLink([]byte("k"), []byte("K"), []byte("v"))
	rows, r = o.InspectExactRows()
	require.Equal(t, ExactDiagnostic{HighWaterBytes: 289, BudgetBytes: 33554432}, r)
	require.Len(t, rows, 1)
}

func TestNonExactObserverHasNoExactRows(t *testing.T) {
	o := Start(nil)
	defer o.Stop()
	finishExactTest()
	rows, ok := o.ExactRows()
	require.Nil(t, rows)
	require.False(t, ok)
}
