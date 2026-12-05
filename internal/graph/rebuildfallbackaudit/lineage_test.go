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
