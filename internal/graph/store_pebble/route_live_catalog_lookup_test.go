package store_pebble

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestLiveRouteRecoveryPreservesOwnerLookupError(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	require.NoError(t, route.owner.catalog.save(t.Context(), id.Root, routeCheckout{
		Identity: &id, Incarnation: uuid.Must(uuid.NewV7()).String(),
		Candidate: routeLocator{Lease: uuid.Must(uuid.NewV7()).String(), Directory: t.TempDir()},
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	activation := &routeActivation{cancel: cancel}
	require.NoError(t, route.enable(ctx, activation))
	defer route.joined.Done()
	_, err := route.recoverLive(ctx, activation)
	require.ErrorContains(t, err, "route outside checkout head root")
	require.ErrorIs(t, liveRoutePinRefusal(t, route, id), ErrStaleBase)
}
