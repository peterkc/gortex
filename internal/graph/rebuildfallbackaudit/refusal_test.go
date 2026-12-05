package rebuildfallbackaudit

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestExactRefusalPredicates(t *testing.T) {
	key, raw := []byte("k"), []byte("data")
	for _, tc := range []struct {
		name, reason string
		tier         Tier
		tiers        []Tier
		site         string
		writer       Writer
		peak         int
		arrange      func(*Observer)
	}{
		{"explicit invalid first", "invalid_tier", V8, []Tier{V8}, "explicit_invalidate", WriterObserver, 0, func(o *Observer) { Invalidate(V8); Invalidate(V2) }},
		{"invalid at inspection", "invalid_tier", V4, []Tier{V4}, "coverage_invalid", WriterObserver, 0, func(o *Observer) { o.report.Invalid[V4] = true }},
		{"unknown tier is not disclosed", "invalid_tier", "unknown", []Tier{}, "proposal_bad_tier", WriterObserver, 0, func(o *Observer) {
			done := BeginEdges()
			defer done()
			ObserveEdge(Tier("private site"), "", &graph.Edge{}, &graph.Edge{})
		}},
		{"proposal outside turn", "invalid_tier", V2, []Tier{V2}, "proposal_without_turn", WriterObserver, 0, func(o *Observer) {
			ObserveEdge(V2, "", &graph.Edge{}, &graph.Edge{})
		}},
		{"selected row mutated", "invalid_tier", V10, []Tier{V10}, "set_after_select", WriterDjango, 130, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, key, raw)
			SetLink(key, raw, linkTag(V2), WriterDjango)
		}},
		{"untagged overwrite", "invalid_tier", "shared", []Tier{V10, V2}, "untagged_overwrite", WriterFactoryChain, 129, func(o *Observer) {
			SetLink(key, raw, linkTag(V2)|linkTag(V10))
			SetLink(key, raw, 0, WriterFactoryChain)
		}},
		{"tombstoned move", "invalid_tier", "shared", []Tier{V10, V4}, "tombstone_successor", WriterCallMoves, 129, func(o *Observer) {
			SetLink(key, raw, linkTag(V4)|linkTag(V10))
			SetLink(key, nil, 0)
			SetLink(key, nil, 0) // repeated deletion retains the predecessor provenance
			CheckLinkSuccessor(key, []byte("next"), true, 0)
		}},
		{"unknown link provenance", "unselected_key", "unknown", []Tier{}, "unselected_link", WriterObserver, 129, func(o *Observer) {
			SetLink(key, raw, LinkTags(1<<14))
		}},
		{"missing completion", "incomplete_tier", V8, []Tier{V8}, "coverage_incomplete", WriterObserver, 0, func(o *Observer) { delete(o.report.Completed, V8) }},
		{"missing count", "incomplete_tier", V7, []Tier{V7}, "coverage_incomplete", WriterObserver, 0, func(o *Observer) { delete(o.report.Counts, V7) }},
		{"worker not finished", "not_finished", "observer", []Tier{}, "worker_not_finished", WriterObserver, 0, func(o *Observer) { o.report.Finished = false }},
		{"turn still open", "open_proposals", "unknown", []Tier{}, "open_turn", WriterObserver, 0, func(o *Observer) { BeginEdges() }},
		{"nested turn already closed", "open_proposals", "unknown", []Tier{}, "nested_turn", WriterObserver, 0, func(o *Observer) { outer := BeginEdges(); inner := BeginEdges(); inner(); outer(); Invalidate(V8) }},
		{"selected key missing", "unselected_key", V10, []Tier{V10}, "unselected_link", WriterObserver, 129, func(o *Observer) { SetLink(key, raw, linkTag(V10)) }},
		{"selected key missing with two tiers", "unselected_key", "shared", []Tier{V1, V10}, "unselected_link", WriterObserver, 129, func(o *Observer) { SetLink(key, raw, linkTag(V1)|linkTag(V10)) }},
		{"duplicate published key", "duplicate_key", V10, []Tier{V10}, "duplicate_selected_key", WriterObserver, 260, func(o *Observer) {
			for _, pending := range [][]byte{[]byte("a"), []byte("b")} {
				SetLink(pending, raw, linkTag(V10))
				SelectLink(pending, key, raw)
			}
		}},
		{"field and link disagree", "digest_conflict", "shared", []Tier{V10, V7}, "field_link_digest", WriterObserver, 387, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, key, raw)
			AcceptFields(key, []byte("other"), []FieldSite{{}})
		}},
		{"selection payload differs", "digest_conflict", V10, []Tier{V10}, "selection_digest", WriterRelations, 129, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, key, []byte("other"))
			Invalidate(V8)
		}},
		{"select without publication key", "unselected_key", V10, []Tier{V10}, "empty_selected_key", WriterRelations, 129, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, nil, raw)
		}},
		{"select same link twice", "duplicate_key", V10, []Tier{V10}, "repeat_selection", WriterRelations, 130, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SelectLink(key, key, raw)
			SelectLink(key, key, raw)
		}},
		{"select deleted link", "invalid_tier", V10, []Tier{V10}, "select_untagged", WriterRelations, 129, func(o *Observer) {
			SetLink(key, raw, linkTag(V10))
			SetLink(key, nil, 0)
			SelectLink(key, key, raw)
		}},
		{"duplicate proposal", "duplicate_key", V4, []Tier{V4}, "repeat_proposal", WriterObserver, 160, func(o *Observer) {
			done := BeginEdges()
			defer done()
			e := &graph.Edge{}
			ObserveEdge(V4, "", e, e)
			ObserveEdge(V4, "", e, e)
		}},
		{"field key missing", "unselected_key", V7, []Tier{V7}, "empty_field_key", WriterContracts, 0, func(o *Observer) {
			AcceptFields(nil, raw, []FieldSite{{}})
		}},
		{"field payload missing", "invalid_tier", V7, []Tier{V7}, "empty_field_payload", WriterContracts, 0, func(o *Observer) {
			AcceptFields(key, nil, []FieldSite{{}})
		}},
		{"duplicate field write", "duplicate_key", V7, []Tier{V7}, "repeat_field_key", WriterContracts, 257, func(o *Observer) {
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
			require.Equal(t, tc.tiers, r.Tiers)
			require.Equal(t, tc.site, r.Site)
			require.Equal(t, tc.writer, r.Writer)
			if tc.site == SiteTombstoneSuccessor || tc.site == SiteSelectUntagged {
				require.Equal(t, DeleteOriginUnknown, r.DeleteOrigin)
				require.Equal(t, WriterPending, r.DeleteWriter)
			} else {
				require.Equal(t, DeleteOriginNone, r.DeleteOrigin)
				require.Empty(t, r.DeleteWriter)
			}
			require.GreaterOrEqual(t, r.ElapsedNS, int64(0))
			encoded, err := json.Marshal(r.Tiers)
			require.NoError(t, err)
			if len(tc.tiers) == 0 {
				require.Equal(t, "[]", string(encoded))
			}
			require.Equal(t, tc.peak, r.HighWaterBytes)
			require.Equal(t, 134217728, r.BudgetBytes)
		})
	}
}

func TestExactRefusalBudgetPeak(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int
		booked int
	}{
		{"default at capacity", 134217728, 134217728},
		{"below capacity", 134217728, 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			finishExactTest()

			// Given room for the initial charge, exactly X is allowed. A
			// subsequent charge bringing the total to X+1 changes no byte counters.
			require.True(t, o.chargeExact(tc.booked, V7, V7, SiteFieldKeyBudget, WriterContracts, tierProvenance(V7)))
			remaining, live, peak := o.exact.remaining, o.exact.live, o.exact.peak
			require.False(t, o.chargeExact(tc.budget-tc.booked+1, V2, V2, SiteProposalBudget, WriterObserver, tierProvenance(V2)))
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
				CheckedWritesByWriter: exactTestWriterCounts(nil),
				EvaluatedWritesByWriter:  exactTestWriterCounts(nil),
				AfterLatchWritesByWriter: exactTestWriterCounts(nil),
				V2ReassertedByWriter:     exactTestWriterCounts(nil),
			}, r.ExactCapacity)
		})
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
	require.Equal(t, 134217728-129, o.exact.remaining)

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
		HighWaterBytes: 449, BudgetBytes: 134217728,
		TierHighWaterBytes: exactTestTierPeaks(map[Tier]int{V2: 449, V4: 160}),
		CheckedWritesByWriter: exactTestWriterCounts(map[Writer]uint64{WriterPending: 1}),
		EvaluatedWritesByWriter:  exactTestWriterCounts(map[Writer]uint64{WriterPending: 1}),
		AfterLatchWritesByWriter: exactTestWriterCounts(nil),
		V2ReassertedByWriter:     exactTestWriterCounts(nil),
	}
	require.Equal(t, want, r.ExactCapacity)
	SelectLink([]byte("k"), []byte("K"), []byte("v"))
	rows, r = o.InspectExactRows()
	require.Empty(t, r.Reason)
	want.CheckedWritesByWriter[WriterRelations] = 1
	want.EvaluatedWritesByWriter[WriterRelations] = 1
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
		HighWaterBytes: 650, BudgetBytes: 134217728, SharedHighWaterBytes: 262,
		TierHighWaterBytes: exactTestTierPeaks(map[Tier]int{V4: 2, V7: 257, V10: 129}),
		CheckedWritesByWriter: exactTestWriterCounts(map[Writer]uint64{WriterPending: 6, WriterRelations: 3, WriterContracts: 1}),
		EvaluatedWritesByWriter:  exactTestWriterCounts(map[Writer]uint64{WriterPending: 6, WriterRelations: 3, WriterContracts: 1}),
		AfterLatchWritesByWriter: exactTestWriterCounts(nil),
		V2ReassertedByWriter:     exactTestWriterCounts(nil),
	}, r.ExactCapacity)
}

func exactTestTierPeaks(nonzero map[Tier]int) map[Tier]int {
	peaks := make(map[Tier]int, 9)
	for _, t := range []Tier{"V1", "V2", "V3", "V4", "V5", "V6", "V7", "V8", "V10"} {
		peaks[t] = nonzero[t]
	}
	return peaks
}

func exactTestWriterCounts(nonzero map[Writer]uint64) map[Writer]uint64 {
	counts := make(map[Writer]uint64, 13)
	for _, w := range []Writer{"pending", "relations", "call_moves", "factory_chain", "value_refs", "django", "grpc", "external_calls", "fn_value", "restore", "contracts", "observer", "lineage_encoder"} {
		counts[w] = nonzero[w]
	}
	return counts
}

func TestExactRefusalKeepsFirstDurationAndWriter(t *testing.T) {
	now := time.Unix(100, 0)
	o := startExact(nil, func() time.Time { return now })
	defer o.Stop()
	require.Zero(t, o.ElapsedNS())
	key, raw := []byte("k"), []byte("v")
	SetLink(key, raw, linkTag(V4)|linkTag(V10), WriterRestore)
	now = now.Add(17 * time.Nanosecond)
	SetLink(key, raw, 0, WriterGRPC)
	now = now.Add(23 * time.Nanosecond)
	Invalidate(V7)
	SetLink(key, raw, 0, WriterValueRefs)
	SelectLink(key, key, raw, WriterRelations)
	CheckLinkSuccessor(key, key, false, 0, WriterExternalCalls)
	AcceptFields(key, raw, []FieldSite{{}})
	_, r := o.InspectExactRows()
	require.Equal(t, "invalid_tier", r.Reason)
	require.Equal(t, "untagged_overwrite", r.Site)
	require.Equal(t, WriterGRPC, r.Writer)
	require.Equal(t, Tier("shared"), r.Tier)
	require.Equal(t, []Tier{V10, V4}, r.Tiers)
	require.Equal(t, int64(17), r.ElapsedNS)
	require.Equal(t, int64(40), o.ElapsedNS())
	want := exactTestWriterCounts(map[Writer]uint64{WriterRestore: 1, WriterGRPC: 1, WriterValueRefs: 1, WriterRelations: 1, WriterExternalCalls: 1, WriterContracts: 1})
	require.Equal(t, want, r.CheckedWritesByWriter)
	require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterRestore: 1, WriterGRPC: 1}), r.EvaluatedWritesByWriter)
	require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterValueRefs: 1, WriterRelations: 1, WriterExternalCalls: 1, WriterContracts: 1}), r.AfterLatchWritesByWriter)
	require.Equal(t, exactTestWriterCounts(nil), r.V2ReassertedByWriter)
	r.Tiers[0] = V1
	r.CheckedWritesByWriter[WriterGRPC] = 123
	r.EvaluatedWritesByWriter[WriterGRPC] = 123
	r.AfterLatchWritesByWriter[WriterGRPC] = 123
	r.V2ReassertedByWriter[WriterGRPC] = 123
	_, again := o.InspectExactRows()
	require.Equal(t, []Tier{V10, V4}, again.Tiers)
	require.Equal(t, want, again.CheckedWritesByWriter)
	require.Equal(t, uint64(1), again.EvaluatedWritesByWriter[WriterGRPC])
	require.Zero(t, again.AfterLatchWritesByWriter[WriterGRPC])
	require.Zero(t, again.V2ReassertedByWriter[WriterGRPC])
	require.Equal(t, int64(17), again.ElapsedNS)
}

func TestExactInspectionRefusalIsRepairableAndUsesInspectionTime(t *testing.T) {
	now := time.Unix(100, 0)
	o := startExact(nil, func() time.Time { return now })
	defer o.Stop()
	now = now.Add(4 * time.Nanosecond)
	_, r := o.InspectExactRows()
	require.Equal(t, "worker_not_finished", r.Site)
	require.Equal(t, int64(4), r.ElapsedNS)
	finishExactTest()
	done := BeginEdges()
	now = now.Add(5 * time.Nanosecond)
	_, r = o.InspectExactRows()
	require.Equal(t, "open_turn", r.Site)
	require.Equal(t, int64(9), r.ElapsedNS)
	done()
	_, r = o.InspectExactRows()
	require.Empty(t, r.Reason)
}

func TestExactInspectionOrderAndUnionOfConflictingTiers(t *testing.T) {
	for _, keys := range [][]string{{"a", "z"}, {"z", "a"}} {
		func() {
			o := StartExact(nil)
			defer o.Stop()
			finishExactTest()
			raw, published := []byte("v"), []byte("published")
			for _, key := range keys {
				tag := linkTag(V2)
				if key == "z" {
					tag = linkTag(V10)
				}
				SetLink([]byte(key), raw, tag)
			}
			_, r := o.InspectExactRows()
			require.Equal(t, "unselected_link", r.Site)
			require.Equal(t, []Tier{V2}, r.Tiers)
			for _, key := range keys {
				SelectLink([]byte(key), published, raw)
			}
			_, r = o.InspectExactRows()
			require.Equal(t, "duplicate_selected_key", r.Site)
			require.Equal(t, Tier("shared"), r.Tier)
			require.Equal(t, []Tier{V10, V2}, r.Tiers)
		}()
	}
}

func TestExactSuccessWriterCountsAndClosedVocabulary(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	finishExactTest()
	SetLink(nil, nil, 0)
	SetLink(nil, nil, 0, WriterFnValue)
	SetLink(nil, nil, 0, Writer("private writer"))
	SelectLink(nil, nil, nil)
	CheckLinkSuccessor(nil, nil, false, 0)
	AcceptFields(nil, nil, nil)
	rows, r := o.InspectExactRows()
	require.Empty(t, r.Reason)
	require.Empty(t, rows)
	require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterPending: 2, WriterFnValue: 1, WriterRelations: 1, WriterCallMoves: 1, WriterContracts: 1}), r.CheckedWritesByWriter)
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
	DeleteLink([]byte("k"), DeleteOriginPolicyRevert)
	require.Zero(t, SavedLink([]byte("k")))
	require.Zero(t, TakeEdge(nil, nil))
	SelectLink([]byte("k"), []byte("K"), []byte("v"))
	AcceptFields([]byte("f"), []byte("v"), []FieldSite{{}})
	CheckLinkSuccessor([]byte("k"), []byte("other"), true, 0, WriterRestore)
	done()
	require.False(t, Enabled())
}

func TestExactWriteSplitAfterInvalidationAndLatch(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	key, raw := []byte("key"), []byte("raw")
	SetLink(key, raw, linkTag(V2))
	DeleteLink(key, DeleteOriginSourceReindex)
	Invalidate(V8)                      // first diagnostic but no exact latch
	SetLink(key, raw, 0, WriterFnValue) // checked and latches
	CheckLinkSuccessor(key, []byte("different"), true, 0, WriterCallMoves)
	DeleteLink(key, DeleteOriginPolicyRevert)
	SetLink(key, raw, 0, WriterFnValue)
	finishExactTest()
	_, r := o.InspectExactRows()
	require.Equal(t, SiteExplicitInvalidate, r.Site)
	require.Equal(t, DeleteOriginNone, r.DeleteOrigin)
	require.Empty(t, r.DeleteWriter)
	require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterPending: 3, WriterFnValue: 2, WriterCallMoves: 1}), r.CheckedWritesByWriter)
	require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterPending: 2, WriterFnValue: 1}), r.EvaluatedWritesByWriter)
	require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterPending: 1, WriterFnValue: 1, WriterCallMoves: 1}), r.AfterLatchWritesByWriter)
	require.Equal(t, exactTestWriterCounts(nil), r.V2ReassertedByWriter)
}

func TestExactSuccessorAfterLatchDoesNotAddInvalidTier(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	key, raw := []byte("key"), []byte("raw")
	SetLink(key, raw, linkTag(V2))
	DeleteLink(key, DeleteOriginPolicyRevert)
	AcceptFields(key, nil, []FieldSite{{}}) // latch V7, not V1
	CheckLinkSuccessor(key, []byte("other"), true, 0)
	finishExactTest()
	_, r := o.InspectExactRows()
	require.Equal(t, SiteEmptyFieldPayload, r.Site)
	require.Equal(t, uint64(1), r.AfterLatchWritesByWriter[WriterCallMoves])
	require.Equal(t, map[Tier]bool{V7: true}, o.Stop().Invalid)
}
