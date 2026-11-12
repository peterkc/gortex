//go:build darwin || linux

package store_pebble

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

func TestOwnedGraphDemotionRefusesBeforeIntentOrTransitionEffects(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	graph := storage.DedicatedGraph{GraphID: "owned", OwnerCheckoutID: row.CheckoutID, FamilyID: row.FamilyID, RepoPrefix: "target", State: storage.DedicatedGraphReady}
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), graph))
	intent := intentRow("keep", row.CheckoutID, storage.IntentSourceCLITrack, "track")
	checkContract(t, c.UpsertTrackingIntent(t.Context(), intent))
	before, files := c.pointer, fileNames(t, c.root)
	req := demotionRequest(row)
	req.OwnedGraphID = graph.GraphID
	for _, request := range []storage.AuthorizeUntrackRequest{req, {Plan: storage.UntrackAuthorizationDemote, OwnedGraphID: "unknown"}, {Plan: storage.UntrackAuthorizationDemote, OwnedGraphID: string([]byte{255})}} {
		out, err := c.AuthorizeUntrack(t.Context(), request)
		var missing *notBuiltError
		if !errors.As(err, &missing) || missing.Capability != "cleanup" || !errors.Is(err, errNotBuilt) || !reflect.DeepEqual(out, storage.AuthorizeUntrackResult{}) {
			t.Fatal(out, err)
		}
		nativeUnchanged(t, c, before, files)
		intents, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
		checkContract(t, err)
		if !reflect.DeepEqual(intents, []storage.TrackingIntent{intent}) {
			t.Fatal(intents)
		}
	}
}

func TestObservationFenceEvictionDoesNotWrapBeforeMinimumPosition(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "head", 0)
	nativePublishClaim(t, c, claim)
	nativeAdoptClaim(t, c, claim)
	row := checkoutRow(t, c, d.Authority.Owner.CheckoutID)
	l := &c.observations
	l.fences = map[nativeObservationKey]*nativeObservationFence{}
	for i := range 4097 {
		l.fences[nativeObservationKey{fmt.Sprint("refused-", i), "inc"}] = &nativeObservationFence{floor: 20}
	}
	key := nativeObservationKey{row.CheckoutID, row.Incarnation}
	l.fences[key] = &nativeObservationFence{floor: 20, stored: row.LastSeen, headEpoch: 20, behind: 2, refused: 15}
	sample := checkoutSample(row, 15)
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), sample))
	got := checkoutRow(t, c, row.CheckoutID)
	if l.next != 1 || len(l.fences) != 4098 || got.HeadTree != row.HeadTree || !strings.Contains(got.LastError, "published at clock 20") {
		t.Fatal(l.next, len(l.fences), got)
	}
	// Once enough accepted observations exist, old positions are reclaimed.
	l.next = 2050
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), sample))
	if len(l.fences) != 1 {
		t.Fatal("old fences were not reclaimed", len(l.fences))
	}
}
func TestObservationReseedsAfterAdoptionWithoutRestart(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	row := checkoutRow(t, c, d.Authority.Owner.CheckoutID)
	// The initial fixture's last-seen is 15; construct the pre-adoption sample
	// at 10 on the same valid row so the process ledger is already populated.
	checkContract(t, c.changeRecords(t.Context(), "fixture clock", func(m *catalogManifest) error {
		r := row
		r.LastSeen = 10
		return nativeCatalogPut(m, nativeCatalogKey("checkout", r.CheckoutID), r)
	}))
	row = checkoutRow(t, c, row.CheckoutID)
	initial := checkoutSample(row, 10)
	initial.State = storage.CheckoutStateReady
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), initial))
	claim := nativeDedicatedClaim(t, c, d, "reseed", 0)
	nativePublishClaim(t, c, claim)
	nativeAdoptClaim(t, c, claim)
	adopted := checkoutRow(t, c, row.CheckoutID)
	sample := checkoutSample(adopted, 15)
	before, files := c.pointer, fileNames(t, c.root)
	for range 2 {
		if err := c.UpdateCheckoutObservation(t.Context(), sample); !errors.Is(err, storage.ErrCatalogObservationFenced) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), sample))
	expected := expectedSample(adopted, sample)
	expected.HeadRef, expected.HeadCommit, expected.HeadTree = adopted.HeadRef, adopted.HeadCommit, adopted.HeadTree
	expected.LastError = "sample diagnosis; head-write-refused: sample at clock 15 kept the head published at clock 20 (tree \"tree-a\")"
	if got := checkoutRow(t, c, row.CheckoutID); got != expected {
		t.Fatalf("got %+v want %+v", got, expected)
	}
}

func TestTrackingIntentIndexKeepsCompleteTupleOrder(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	other := row
	other.CheckoutID = "target/child"
	other.Incarnation = "other"
	other.AdminName = "other"
	checkContract(t, c.AllocateCheckout(t.Context(), other))
	rows := []storage.TrackingIntent{intentRow("z", row.CheckoutID, storage.IntentSourceManualConfig, "z"), intentRow("a", row.CheckoutID, storage.IntentSourceCLITrack, "/字"), intentRow("b", row.CheckoutID, storage.IntentSourceCLITrack, "/字/child")}
	for _, r := range rows {
		checkContract(t, c.UpsertTrackingIntent(t.Context(), r))
	}
	checkContract(t, c.UpsertTrackingIntent(t.Context(), intentRow("decoy", other.CheckoutID, storage.IntentSourceCLITrack, "/字")))
	got, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
	checkContract(t, err)
	if !reflect.DeepEqual(got, []storage.TrackingIntent{rows[1], rows[2], rows[0]}) {
		t.Fatal(got)
	}
}
