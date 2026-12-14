package store_pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiveRouteActivationCannotBeReplacedOrReopenAfterStop(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	first := &routeActivation{cancel: func() {}}
	require.NoError(t, route.enable(t.Context(), first))
	other := &routeActivation{cancel: func() {}}
	err := route.enable(t.Context(), other)
	if err == nil {
		route.joined.Done()
		route.active = first
	}
	route.joined.Done()
	route.active = nil
	require.ErrorIs(t, err, ErrStaleBase, "active route cannot be displaced by a second start")
	require.NoError(t, route.Stop())
	err = route.enable(t.Context(), &routeActivation{cancel: func() {}})
	if err == nil {
		route.joined.Done()
	}
	require.ErrorIs(t, err, ErrStaleBase, "stopped route cannot be reactivated")
}

func TestLiveRouteKeepsObserveAndCaptureFailures(t *testing.T) {
	for _, tc := range []string{"observe", "capture"} {
		t.Run(tc, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			fault := errors.New(tc + " failed")
			captureCalls := 0
			diagnostic, err := route.Start(t.Context(), func(context.Context) (RouteCheckoutIdentity, error) {
				if tc == "observe" {
					return id, fault
				}
				return id, nil
			}, func(context.Context, func(Witness, RouteWorker) error) error {
				captureCalls++
				return fault
			})
			require.NoError(t, diagnostic)
			require.True(t, err == fault, "keep the exact pre-decision error, not a stale or no-publication error: %v", err)
			if tc == "observe" {
				require.Zero(t, captureCalls, "observation failure stops before capture")
			} else {
				require.Equal(t, 1, captureCalls)
			}
			_, _, pinErr := route.Pin(id)
			require.ErrorIs(t, pinErr, fault)
		})
	}
}
