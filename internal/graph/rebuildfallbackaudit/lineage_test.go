package rebuildfallbackaudit

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func finishExactTest() {
	for _, tier := range tiers {
		Complete(tier)
	}
	Finish()
}

func TestExactRowsRequireAcceptedAndSelectedWrites(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	done := BeginEdges()
	before := &graph.Edge{From: "source", Kind: graph.EdgeReads, To: "unresolved::x", FilePath: "test.go", Line: 1}
	after := *before
	after.To = "target"
	ObserveEdge(V1, "same_dir_field", before, &after)
	ObserveEdge(V4, "rendered_child_bare_name", before, &after)
	tags := TakeEdge(before, &after)
	require.NotZero(t, tags)
	require.Zero(t, TakeEdge(before, &after))
	done()

	pending := []byte("saved-key")
	SetLink(pending, []byte("accepted"), tags)
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok, "live tagged row not in the seal")
	SelectLink(pending, []byte("edge"), []byte("accepted"))
	rows, ok := o.ExactRows()
	require.True(t, ok)
	require.Len(t, rows, 1)
	digest := sha256.Sum256([]byte("accepted"))
	require.Equal(t, PublishedRow{Key: "65646765", SHA256: hex.EncodeToString(digest[:]), Links: []Tier{V1, V4}}, rows[0])
	require.Empty(t, o.Stop().Invalid, "the qualified JSON snapshot has no false invalid flags")
}

func TestExactUnrelatedEqualRefreshCannotKeepTag(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	key, raw := []byte("identity"), []byte("unchanged encoded edge")
	SetLink(key, raw, linkTag(V10))
	SetLink(key, raw, 0)
	require.Zero(t, SavedLink(key))
	SelectLink(key, key, raw)
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok)
	require.True(t, o.Stop().Invalid[V1])
}

func TestExactDuplicateProposalOrMismatchedSelectionInvalidates(t *testing.T) {
	for _, name := range []string{"ambiguous proposal", "changed payload"} {
		t.Run(name, func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			if name == "ambiguous proposal" {
				done := BeginEdges()
				before := &graph.Edge{From: "a", To: "unknown"}
				after := &graph.Edge{From: "a", To: "known"}
				ObserveEdge(V10, "bare_scope.parameter", before, after)
				ObserveEdge(V10, "bare_scope.parameter", before, after)
				done()
			} else {
				SetLink([]byte("key"), []byte("old"), linkTag(V10))
				SelectLink([]byte("key"), []byte("key"), []byte("changed"))
			}
			finishExactTest()
			_, ok := o.ExactRows()
			require.False(t, ok)
		})
	}
}

func TestExactProposalOutsideTurnInvalidates(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	before := &graph.Edge{From: "a", To: "unknown"}
	after := &graph.Edge{From: "a", To: "known"}
	ObserveEdge(V10, "bare_scope.parameter", before, after)
	require.Zero(t, TakeEdge(before, after))
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok)
	require.True(t, o.Stop().Invalid[V10])
}

func TestExactRowsRequireWorkerCompletionAndClosedTurn(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	for _, tier := range tiers {
		Complete(tier)
	}
	_, ok := o.ExactRows()
	require.False(t, ok, "completed tiers alone cannot qualify an unfinished worker")
	done := BeginEdges()
	Finish()
	_, ok = o.ExactRows()
	require.False(t, ok, "a worker finish cannot qualify while a turn remains open")
	done()
	_, ok = o.ExactRows()
	require.True(t, ok)
}

func TestExactWriteAfterSelectionInvalidates(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	key, raw := []byte("key"), []byte("raw")
	tags := linkTag(V10)
	SetLink(key, raw, tags)
	SelectLink(key, key, raw)
	SetLink(key, raw, tags)
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok)
	require.True(t, o.Stop().Invalid[V1])
}

func TestExactBudgetExhaustionInvalidates(t *testing.T) {
	for _, tc := range []struct {
		name string
		tier Tier
		provenance Tier
		site string
		writer Writer
		add  func(*Observer)
	}{
		{"proposal", V10, V10, "proposal_budget", WriterObserver, func(o *Observer) {
			done := BeginEdges()
			defer done()
			ObserveEdge(V10, "bare_scope.parameter", &graph.Edge{To: "old"}, &graph.Edge{To: "new"})
		}},
		{"live key", V1, V10, "pending_key_budget", WriterPending, func(o *Observer) { SetLink([]byte("x"), []byte("raw"), linkTag(V10)) }},
		{"published key", V1, V10, "selected_key_budget", WriterRelations, func(o *Observer) {
			SetLink([]byte("x"), []byte("raw"), linkTag(V10))
			o.exact.remaining = 0
			SelectLink([]byte("x"), []byte("published"), []byte("raw"))
		}},
		{"field key", V7, V7, "field_key_budget", WriterContracts, func(o *Observer) { AcceptFields([]byte("x"), []byte("raw"), []FieldSite{{Name: "binding"}}) }},
		{"field site", V7, V7, "field_site_budget", WriterContracts, func(o *Observer) {
			o.exact.remaining = 128 + len("x")
			AcceptFields([]byte("x"), []byte("raw"), []FieldSite{{Name: "binding"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			if tc.name != "published key" {
				o.exact.remaining = 0
			}
			tc.add(o)
			finishExactTest()
			rows, r := o.InspectExactRows()
			require.Nil(t, rows)
			require.Equal(t, "budget", r.Reason)
			require.Equal(t, tc.site, r.Site)
			require.Equal(t, tc.writer, r.Writer)
			require.Equal(t, tc.provenance, r.Tier)
			require.Equal(t, []Tier{tc.provenance}, r.Tiers)
			require.True(t, o.Stop().Invalid[tc.tier])
		})
	}
}

func TestExactTaggedDeletionAndKeyReuse(t *testing.T) {
	for _, mode := range []string{"delete", "untagged successor", "tagged successor", "different key same target", "different target"} {
		t.Run(mode, func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			old, next, raw := []byte("old"), []byte("next"), []byte("payload")
			tags := linkTag(V10)
			SetLink(old, raw, tags)
			charged := o.exact.remaining
			SetLink(old, nil, 0)
			require.Zero(t, SavedLink(old))
			require.Equal(t, charged, o.exact.remaining, "deleted key remains charged")
			wantOK, wantRows := true, 0
			var wantSite string
			switch mode {
			case "untagged successor":
				SetLink(old, raw, 0, WriterFactoryChain)
				wantOK = false
				wantSite = "untagged_overwrite"
			case "tagged successor":
				SetLink(old, raw, tags)
				SelectLink(old, old, raw)
				wantRows = 1
			case "different key same target", "different target":
				same := mode == "different key same target"
				CheckLinkSuccessor(old, next, same, 0)
				SetLink(next, raw, 0)
				wantOK = !same
				if same {
					wantSite = "tombstone_successor"
				}
			}
			finishExactTest()
			rows, diagnostic := o.InspectExactRows()
			require.Equal(t, wantOK, diagnostic.Reason == "")
			require.Len(t, rows, wantRows)
			if !wantOK {
				require.Equal(t, "invalid_tier", diagnostic.Reason)
				require.Equal(t, wantSite, diagnostic.Site)
				require.Equal(t, V10, diagnostic.Tier)
				require.Equal(t, []Tier{V10}, diagnostic.Tiers)
			} else if wantRows == 1 {
				sum := sha256.Sum256(raw)
				require.Equal(t, []PublishedRow{{Key: "6f6c64", SHA256: hex.EncodeToString(sum[:]), Links: []Tier{V10}}}, rows)
			}
		})
	}
}

func TestExactNestedTurnCannotQualify(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	outer := BeginEdges()
	inner := BeginEdges()
	inner()
	outer()
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok)
	require.True(t, o.Stop().Invalid[V1])
}

func TestExactDoubleSelectionCannotQualify(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	key, raw := []byte("k"), []byte("raw")
	SetLink(key, raw, linkTag(V10))
	SelectLink(key, key, raw)
	SelectLink(key, key, raw)
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok)
	require.True(t, o.Stop().Invalid[V1])
}

func TestExactDuplicateFieldsCannotQualify(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	key, raw := []byte("k"), []byte("raw")
	fields := []FieldSite{{Name: "binding"}}
	AcceptFields(key, raw, fields)
	AcceptFields(key, raw, fields)
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok)
	require.True(t, o.Stop().Invalid[V7])
}

func TestExactDuplicatePublishedKeyCannotQualify(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	published, raw := []byte("shared"), []byte("raw")
	for _, key := range []string{"first", "second"} {
		SetLink([]byte(key), raw, linkTag(V10))
		SelectLink([]byte(key), published, raw)
	}
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok)
}

func TestExactUnequalFieldAndLinkDigestCannotQualify(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	key, raw := []byte("k"), []byte("live link bytes")
	SetLink(key, raw, linkTag(V10))
	SelectLink(key, key, raw)
	AcceptFields(key, []byte("different bytes"), []FieldSite{{Name: "binding"}})
	finishExactTest()
	_, ok := o.ExactRows()
	require.False(t, ok)
}

func TestExactPolicyRevertRetirementByDifferentWriter(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	// Equal and changed bytes both qualify; neither carries the old chooser.
	for _, tc := range []struct {
		key, raw string
		writer   Writer
	}{
		{"equal", "old", WriterFnValue},
		{"changed", "new", WriterValueRefs},
	} {
		key := []byte(tc.key)
		SetLink(key, []byte("old"), linkTag(V2))
		charged := o.exact.remaining
		DeleteLink(key, DeleteOriginPolicyRevert)
		DeleteLink(key, DeleteOriginExplicit, tc.writer) // duplicate cannot replace provenance
		require.Equal(t, charged, o.exact.remaining)
		require.Zero(t, SavedLink(key))
		SetLink(key, []byte(tc.raw), 0, tc.writer)
		require.Zero(t, SavedLink(key))
		SelectLink(key, key, []byte(tc.raw))
	}
	finishExactTest()
	rows, r := o.InspectExactRows()
	require.Empty(t, r.Reason)
	require.Empty(t, rows)
	require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterFnValue: 1, WriterValueRefs: 1}), r.V2ReassertedByWriter)
	require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterPending: 4, WriterFnValue: 2, WriterValueRefs: 2, WriterRelations: 2}), r.EvaluatedWritesByWriter)
	require.Equal(t, r.EvaluatedWritesByWriter, r.CheckedWritesByWriter)
	require.Equal(t, exactTestWriterCounts(nil), r.AfterLatchWritesByWriter)
}

func TestExactRetirementRejectsMissingConjunct(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		tags                    LinkTags
		deleteOrigin            DeleteOrigin
		deleteWriter, putWriter Writer
		wantOrigin              DeleteOrigin
	}{
		{"live equal refresh", linkTag(V2), "", WriterPending, WriterFnValue, DeleteOriginNone},
		{"same writer", linkTag(V2), DeleteOriginPolicyRevert, WriterFnValue, WriterFnValue, DeleteOriginPolicyRevert},
		{"unrecognized writer", linkTag(V2), DeleteOriginPolicyRevert, WriterFnValue, Writer("private"), DeleteOriginPolicyRevert},
		{"legacy deletion", linkTag(V2), DeleteOriginUnknown, WriterPending, WriterFnValue, DeleteOriginUnknown},
		{"invalid origin", linkTag(V2), DeleteOrigin("private-origin"), WriterPending, WriterFnValue, DeleteOriginUnknown},
		{"diagnostic-only origin", linkTag(V2), DeleteOriginNone, WriterPending, WriterFnValue, DeleteOriginUnknown},
		{"explicit", linkTag(V2), DeleteOriginExplicit, WriterPending, WriterFnValue, DeleteOriginExplicit},
		{"source reindex", linkTag(V2), DeleteOriginSourceReindex, WriterPending, WriterFnValue, DeleteOriginSourceReindex},
		{"other tier", linkTag(V10), DeleteOriginPolicyRevert, WriterPending, WriterFnValue, DeleteOriginPolicyRevert},
		{"mixed tiers", linkTag(V2) | linkTag(V10), DeleteOriginPolicyRevert, WriterPending, WriterFnValue, DeleteOriginPolicyRevert},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			key, raw := []byte("key"), []byte("equal")
			SetLink(key, raw, tc.tags)
			if tc.deleteOrigin == DeleteOriginUnknown {
				SetLink(key, nil, 0) // undocumented legacy route
			} else if tc.deleteOrigin != "" {
				DeleteLink(key, tc.deleteOrigin, tc.deleteWriter)
			}
			SetLink(key, raw, 0, tc.putWriter)
			finishExactTest()
			rows, r := o.InspectExactRows()
			require.Nil(t, rows)
			require.Equal(t, "invalid_tier", r.Reason)
			require.Equal(t, SiteUntaggedOverwrite, r.Site)
			require.Equal(t, tc.wantOrigin, r.DeleteOrigin)
			if tc.wantOrigin == DeleteOriginNone {
				require.Empty(t, r.DeleteWriter)
			} else {
				require.Equal(t, tc.deleteWriter, r.DeleteWriter)
			}
			require.Equal(t, exactTestWriterCounts(nil), r.V2ReassertedByWriter)
		})
	}
}

func TestExactRetiredRowSelectionAndMutation(t *testing.T) {
	for _, tc := range []struct {
		name, site string
		mutate     func([]byte, []byte)
	}{
		{"missing selection", SiteUnselectedLink, func(key, raw []byte) {}},
		{"wrong selection bytes", SiteSelectionDigest, func(key, raw []byte) { SelectLink(key, key, []byte("old")) }},
		{"repeat selection", SiteRepeatSelection, func(key, raw []byte) { SelectLink(key, key, raw); SelectLink(key, key, raw) }},
		{"selected delete", SiteSetAfterSelect, func(key, raw []byte) { SelectLink(key, key, raw); DeleteLink(key, DeleteOriginPolicyRevert) }},
		{"selected put", SiteSetAfterSelect, func(key, raw []byte) { SelectLink(key, key, raw); SetLink(key, raw, linkTag(V2)) }},
		{"duplicate untagged put", SiteUntaggedOverwrite, func(key, raw []byte) { SetLink(key, raw, 0, WriterGRPC) }},
		{"reasserted delete then reuse", SiteUntaggedOverwrite, func(key, raw []byte) { DeleteLink(key, DeleteOriginPolicyRevert); SetLink(key, raw, 0, WriterGRPC) }},
		{"duplicate selection destination", SiteDuplicateSelectedKey, func(key, raw []byte) {
			SelectLink(key, key, raw)
			SetLink([]byte("other"), raw, linkTag(V10))
			SelectLink([]byte("other"), key, raw)
		}},
		{"conflicting independent field digest", SiteFieldLinkDigest, func(key, raw []byte) {
			SelectLink(key, key, raw)
			AcceptFields(key, []byte("different"), []FieldSite{{}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			key, raw := []byte("key"), []byte("new")
			SetLink(key, []byte("old"), linkTag(V2))
			DeleteLink(key, DeleteOriginPolicyRevert)
			SetLink(key, raw, 0, WriterFnValue)
			tc.mutate(key, raw)
			finishExactTest()
			rows, r := o.InspectExactRows()
			require.Nil(t, rows)
			require.Equal(t, tc.site, r.Site)
			require.Equal(t, exactTestWriterCounts(map[Writer]uint64{WriterFnValue: 1}), r.V2ReassertedByWriter)
		})
	}
}

func TestExactTaggedSuccessorCannotReuseStalePolicyRevert(t *testing.T) {
	for _, origin := range []DeleteOrigin{DeleteOriginNone, DeleteOriginSourceReindex} {
		t.Run(string(origin), func(t *testing.T) {
			o := StartExact(nil)
			defer o.Stop()
			key, raw := []byte("key"), []byte("raw")
			SetLink(key, raw, linkTag(V2))
			DeleteLink(key, DeleteOriginPolicyRevert)
			SetLink(key, raw, linkTag(V2))
			if origin != DeleteOriginNone {
				DeleteLink(key, origin)
			}
			SetLink(key, raw, 0, WriterFnValue)
			finishExactTest()
			_, r := o.InspectExactRows()
			require.Equal(t, SiteUntaggedOverwrite, r.Site)
			require.Equal(t, origin, r.DeleteOrigin)
			require.Equal(t, exactTestWriterCounts(nil), r.V2ReassertedByWriter)
		})
	}
}

func TestExactDuplicateDeleteCannotUpgradeProvenance(t *testing.T) {
	o := StartExact(nil)
	defer o.Stop()
	key, raw := []byte("key"), []byte("raw")
	SetLink(key, raw, linkTag(V2))
	SetLink(key, nil, 0)
	DeleteLink(key, DeleteOriginPolicyRevert)
	SetLink(key, raw, 0, WriterFnValue)
	finishExactTest()
	_, r := o.InspectExactRows()
	require.Equal(t, SiteUntaggedOverwrite, r.Site)
	require.Equal(t, DeleteOriginUnknown, r.DeleteOrigin)
	require.Equal(t, WriterPending, r.DeleteWriter)
	require.Equal(t, exactTestWriterCounts(nil), r.V2ReassertedByWriter)
}
