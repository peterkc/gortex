package store_pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func TestLiveRouteRevocationClosesRecoveryAndReservationBeforeCatalog(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	activation := &routeActivation{cancel: func() {}}
	require.NoError(t, route.enable(t.Context(), activation))
	require.NoError(t, route.Disable())
	route.joined.Done()
	require.NoError(t, route.owner.catalog.set(routeCatalogKey(id.Root), []byte("{"), pebble.Sync))
	_, err := route.recoverLive(t.Context(), activation)
	require.ErrorIs(t, err, ErrStaleBase, "revoked recovery must not read the corrupt catalog row")
	_, _, err = route.reserve(t.Context(), activation, Witness{Profile: FullProfile}, false)
	require.ErrorIs(t, err, ErrStaleBase, "revoked reservation must not read the corrupt catalog row")
}

func TestLiveRouteFailedReservationDoesNotRunWorker(t *testing.T) {
	for _, tc := range []string{"read", "write"} {
		t.Run(tc, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			require.NoError(t, route.owner.catalog.save(t.Context(), id.Root, routeCheckout{Incarnation: testHeadIncarnation, Identity: &id}))
			fault := errors.New("candidate catalog write failed")
			var lookupErr error
			var ran bool
			_, err := route.Start(t.Context(), liveRouteObservation(id), func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
				if tc == "read" {
					require.NoError(t, route.owner.catalog.set(routeCatalogKey(id.Root), []byte("{"), pebble.Sync))
					_, lookupErr = route.owner.lookup()
					require.Error(t, lookupErr)
				} else {
					route.owner.catalog.set = func([]byte, []byte, *pebble.WriteOptions) error { return fault }
				}
				return decide(Witness{Profile: FullProfile}, func(context.Context, string, string, RouteOffer) error {
					ran = true
					return nil
				})
			})
			require.False(t, ran, "a candidate must be reserved before launch")
			if tc == "read" {
				require.EqualError(t, err, lookupErr.Error())
			} else {
				require.ErrorIs(t, err, fault)
			}
		})
	}
}
