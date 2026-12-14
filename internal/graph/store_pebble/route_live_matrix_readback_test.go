package store_pebble

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func TestLiveRouteReadbackDistinguishesColdUnknownAndUnreadableCatalog(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
	row := ownerTestRow(t, &route.owner)
	head := route.serving.head
	build := &routeBuild{owner: &route.owner, locator: row.Serving, head: head}
	current, err := route.checkSwitchReadback(t.Context(), build)
	require.NoError(t, err)
	require.True(t, current)

	require.NoError(t, head.db.Delete(publicationWitnessKey, pebble.Sync))
	current, err = route.checkSwitchReadback(t.Context(), build)
	require.ErrorIs(t, err, ErrNotPublished)
	require.False(t, current, "unreadable candidate publication cannot be selected")

	build.locator = routeLocator{Lease: "different"}
	current, err = route.checkSwitchReadback(t.Context(), build)
	require.ErrorIs(t, err, ErrStaleBase, "a third locator must not look like successful readback")
	require.False(t, current)

	row.Serving, row.Publication = routeLocator{}, LocalPublicationRecord{}
	require.NoError(t, route.owner.catalog.save(t.Context(), id.Root, row))
	current, err = route.checkSwitchReadback(t.Context(), build)
	require.NoError(t, err, "a cold route can observe the exact zero prior locator")
	require.False(t, current)

	require.NoError(t, route.owner.catalog.set(routeCatalogKey(id.Root), []byte("{"), pebble.Sync))
	_, want := route.owner.lookup()
	require.Error(t, want)
	current, err = route.checkSwitchReadback(t.Context(), build)
	require.EqualError(t, err, want.Error(), "keep the actual catalog lookup error")
	require.False(t, current)
}

func TestRouteCatalogRechecksContextAfterLastCallback(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	stages := ownerTestStages(t, "package a", StageSearch, nil)
	cancelAtWrite := false
	var cancel context.CancelFunc
	observe := func(context.Context) (RouteCheckoutIdentity, error) {
		if cancelAtWrite {
			cancel()
		}
		return id, nil
	}
	// Cancel at the end of the final validation callback, after admission.
	// The direct catalog call keeps that timing independent of other fences.
	startTestLiveRoute(t, route, stages)
	row := ownerTestRow(t, &route.owner)
	h := route.serving.head
	row.Candidate, row.Serving = row.Serving, routeLocator{}
	publication := row.Publication
	row.Publication = LocalPublicationRecord{}
	require.NoError(t, route.owner.catalog.save(t.Context(), id.Root, row))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cancel, cancelAtWrite = stop, true
	err := route.owner.catalog.switchCheckedHead(ctx, id.Root, row.Incarnation, routeLocator{}, row.Candidate, nil, h, publication, func() error {
		_, err := observe(ctx)
		return err
	})
	require.ErrorIs(t, err, context.Canceled, "a cancelled CAS must leave the reservation unchanged")
	require.Equal(t, row, ownerTestRow(t, &route.owner))
}

func TestLiveRouteStopsBeforeIngestIfRevokedDuringRetain(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	stages := ownerTestStages(t, "package a", StageSearch, nil)
	var acked bool
	_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, func(ctx context.Context, _ string, incarnation string, offer RouteOffer) error {
			tables := stages[0]
			tables.Incarnation = incarnation
			return offer(context.WithoutCancel(ctx), tables, route.Disable, func() error { acked = true; return nil })
		})
	})
	require.ErrorIs(t, err, ErrStaleBase)
	require.False(t, acked)
	for _, file := range stages[0].Files {
		require.FileExists(t, filepath.Join(stages[0].Dir, file), "revocation before ingest must leave the incoming table untouched")
	}
}

func TestLiveRouteRevokedActivationCannotInstallCurrentHead(t *testing.T) {
	route := &LiveRoute{active: &routeActivation{cancel: func() {}}, heads: make(map[string]*liveRouteHead)}
	stale := &routeActivation{cancel: func() {}}
	head := &liveRouteHead{head: &Head{directory: "new"}}
	require.False(t, route.setServing(stale, head, true), "revoked activation must not install even a checked head")
	require.Nil(t, route.serving)
	require.Zero(t, head.refs)
}
