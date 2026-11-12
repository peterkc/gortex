//go:build darwin || linux

package store_pebble

import (
	"errors"
	"reflect"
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
