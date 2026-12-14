package store_pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type routeMatrixRandom func([]byte) (int, error)

func (f routeMatrixRandom) Read(p []byte) (int, error) { return f(p) }

func TestLiveRouteDoesNotReserveAfterRandomFailure(t *testing.T) {
	for _, existing := range []bool{false, true} {
		dir, id := liveRouteFixture(t)
		route := openTestLiveRoute(t, dir, id)
		if existing {
			require.NoError(t, route.owner.catalog.save(t.Context(), id.Root,
				routeCheckout{Incarnation: testHeadIncarnation, Identity: &id}))
		}
		fault := errors.New("UUID random source failed")
		uuid.SetRand(routeMatrixRandom(func([]byte) (int, error) { return 0, fault }))
		t.Cleanup(func() { uuid.SetRand(nil) })
		var workerRan bool
		_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
			return decide(Witness{Profile: FullProfile}, func(context.Context, string, string, RouteOffer) error {
				workerRan = true
				return nil
			})
		})
		uuid.SetRand(nil)
		require.ErrorIs(t, err, fault, "a failed UUID read is an exact refusal")
		require.False(t, workerRan)
		row, err := route.owner.catalog.lookup(id.Root)
		require.NoError(t, err)
		require.Zero(t, row.Candidate)
	}
}

func TestLiveRouteChecksActivationAgainAfterIdentityAllocation(t *testing.T) {
	for _, existing := range []bool{false, true} {
		dir, id := liveRouteFixture(t)
		route := openTestLiveRoute(t, dir, id)
		activation := &routeActivation{cancel: func() {}}
		require.NoError(t, route.enable(t.Context(), activation))
		if existing {
			route.owner.incarnation = testHeadIncarnation
			require.NoError(t, route.owner.catalog.save(t.Context(), id.Root,
				routeCheckout{Incarnation: testHeadIncarnation, Identity: &id}))
		}
		uuid.SetRand(routeMatrixRandom(func(p []byte) (int, error) {
			// Revoke at the only blocking dependency between the two checks.
			require.NoError(t, route.Disable())
			clear(p)
			return len(p), nil
		}))
		t.Cleanup(func() { uuid.SetRand(nil) })
		var err error
		if existing {
			b, _, reserveErr := route.reserve(t.Context(), activation, Witness{Profile: FullProfile}, false)
			if b != nil {
				require.NoError(t, b.head.Close())
			}
			err = reserveErr
		} else {
			_, err = route.recoverLive(t.Context(), activation)
		}
		uuid.SetRand(nil)
		route.joined.Done()
		require.ErrorIs(t, err, ErrStaleBase)
		row, err := route.owner.catalog.lookup(id.Root)
		require.NoError(t, err)
		if existing {
			require.Equal(t, testHeadIncarnation, row.Incarnation)
		} else {
			require.Empty(t, row.Incarnation, "revoked recovery cannot write the initial catalog row")
		}
		require.Zero(t, row.Candidate, "revoked reservation cannot write a candidate locator")
	}
}
