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
			require.Equal(t, tc.reason, r.Reason)
			require.Equal(t, tc.tier, r.Tier)
			require.Equal(t, tc.peak, r.HighWaterBytes)
			require.Equal(t, 33554432, r.BudgetBytes)
		})
	}
}

func TestExactRefusalBudgetPeak(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int
		booked int
	}{
		{"default at capacity", 33554432, 33554432},
		{"pilot at capacity", 1073741824, 1073741824},
		{"below capacity", 33554432, 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := StartExactWithBudget(nil, tc.budget)
			require.NoError(t, err)
			defer o.Stop()
			finishExactTest()

			// Given room for the initial charge, exactly X is allowed. A
			// subsequent charge bringing the total to X+1 changes no byte counters.
			require.True(t, o.chargeExact(tc.booked, V7, V7))
			remaining, live, peak := o.exact.remaining, o.exact.live, o.exact.peak
			require.False(t, o.chargeExact(tc.budget-tc.booked+1, V2, V2))
			require.Equal(t, remaining, o.exact.remaining)
			require.Equal(t, live, o.exact.live)
			require.Equal(t, peak, o.exact.peak)
			Invalidate(V8) // The first refusal still wins.
			rows, r := o.InspectExactRows()
			require.Nil(t, rows)
			require.Equal(t, "budget", r.Reason)
			require.Equal(t, V2, r.Tier)
			require.Equal(t, ExactCapacity{
				HighWaterBytes: tc.booked, BudgetBytes: tc.budget,
				TierHighWaterBytes: exactTestTierPeaks(map[Tier]int{V7: tc.booked}),
			}, r.ExactCapacity)
		})
	}
}

func TestExactBudgetRejectsUnsupportedCap(t *testing.T) {
	for _, budget := range []int{-1, 0, 512 << 20, 1073741825} {
		o, err := StartExactWithBudget(nil, budget)
		require.Error(t, err)
		require.Nil(t, o)
		require.False(t, Enabled(), "invalid budget must not start an observer")
	}
}

func TestExactRefusalPeakAcrossRefund(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	finishExactTest()
	SetLink([]byte("k"), []byte("v"), linkTag(V2)) // 129 retained bytes

	// Given a retained V2 booking, distinct proposals add 160 each.
	// When a second tier proposes the same pair, its tag does not rebook it.
	first, second := &graph.Edge{Line: 1}, &graph.Edge{Line: 2}
	done := BeginEdges()
	ObserveEdge(V2, "", first, first)
	ObserveEdge(V4, "", first, first)
	ObserveEdge(V2, "", second, second)
	require.Equal(t, linkTag(V2)|linkTag(V4), TakeEdge(first, first))
	_, open := o.InspectExactRows()
	require.Equal(t, "open_proposals", open.Reason)
	require.Equal(t, exactTestTierPeaks(map[Tier]int{V2: 449}), open.TierHighWaterBytes)
	done()
	require.Equal(t, 129, o.exact.live[tierBucket(V2)])
	require.Zero(t, o.exact.live[tierBucket(V4)])
	require.Equal(t, 33554432-129, o.exact.remaining)

	// Later and smaller turns must not erase the first peak or add their
	// independent tier peaks to the overall peak.
	for _, tier := range []Tier{V4, V2} {
		done = BeginEdges()
		ObserveEdge(tier, "", first, first)
		done()
	}
	rows, r := o.InspectExactRows()
	require.Nil(t, rows)
	require.Equal(t, "unselected_key", r.Reason)
	require.Equal(t, V2, r.Tier)
	want := ExactCapacity{
		HighWaterBytes: 449, BudgetBytes: 33554432,
		TierHighWaterBytes: exactTestTierPeaks(map[Tier]int{V2: 449, V4: 160}),
	}
	require.Equal(t, want, r.ExactCapacity)
	SelectLink([]byte("k"), []byte("K"), []byte("v"))
	rows, r = o.InspectExactRows()
	require.Empty(t, r.Reason)
	require.Equal(t, want, r.ExactCapacity)
	require.Len(t, rows, 1)
}

func TestExactCapacityAttributesRetainedAndSelectedKeysAtChargeTime(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	raw := []byte("data")
	unique, joint, unknown := []byte("k"), []byte("j"), []byte("u")
	SetLink(unique, raw, linkTag(V10))              // V10: 129
	SetLink(unique, nil, 0)
	SetLink(unique, raw, linkTag(V10)|linkTag(V3))  // reuse; ownership stays V10
	SelectLink(unique, []byte("K"), raw)            // shared: 1
	SetLink(joint, raw, linkTag(V1)|linkTag(V4))    // shared: +129
	SetLink(joint, raw, linkTag(V4))                // reuse; ownership stays shared
	SelectLink(joint, []byte("JJ"), raw)            // V4: 2
	SetLink(unknown, raw, LinkTags(1<<14))          // shared: +129
	SelectLink(unknown, []byte("UUU"), raw)         // shared: +3
	AcceptFields([]byte("f"), raw, []FieldSite{{}}) // V7: 257
	finishExactTest()

	rows, r := o.InspectExactRows()
	require.Empty(t, r.Reason)
	require.Len(t, rows, 4)
	require.Equal(t, ExactCapacity{
		HighWaterBytes: 650, BudgetBytes: 33554432, SharedHighWaterBytes: 262,
		TierHighWaterBytes: exactTestTierPeaks(map[Tier]int{V4: 2, V7: 257, V10: 129}),
	}, r.ExactCapacity)
}

func exactTestTierPeaks(nonzero map[Tier]int) map[Tier]int {
	peaks := make(map[Tier]int, 9)
	for _, t := range []Tier{"V1", "V2", "V3", "V4", "V5", "V6", "V7", "V8", "V10"} {
		peaks[t] = nonzero[t]
	}
	return peaks
}

func TestNonExactObserverHasNoExactRows(t *testing.T) {
	o := Start(nil)
	defer o.Stop()
	finishExactTest()
	rows, ok := o.ExactRows()
	require.Nil(t, rows)
	require.False(t, ok)
}

func TestExactCapacityOffDoesNotObserve(t *testing.T) {
	require.False(t, Enabled())
	require.False(t, ExactEnabled())
	done := BeginEdges()
	// The OFF observer does not dereference sites, retain keys, or collect fields.
	ObserveEdge(V1, "", nil, nil)
	SetLink([]byte("k"), []byte("v"), linkTag(V1))
	require.Zero(t, SavedLink([]byte("k")))
	require.Zero(t, TakeEdge(nil, nil))
	SelectLink([]byte("k"), []byte("K"), []byte("v"))
	AcceptFields([]byte("f"), []byte("v"), []FieldSite{{}})
	done()
	require.False(t, Enabled())
}
