package store_pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiveRouteColdWorkerFailureIsNotStale(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	fault := errors.New("cold worker failed")
	diagnostic, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		require.ErrorIs(t, liveRoutePinRefusal(t, route, id), ErrNotPublished)
		return decide(Witness{Profile: FullProfile}, func(context.Context, string, string, RouteOffer) error {
			return fault
		})
	})
	require.NoError(t, diagnostic)
	require.ErrorIs(t, err, fault, "a cold route has no checked head to reuse")
	require.NotErrorIs(t, err, ErrStaleBase, "a cold failure cannot make a prior head stale")
}

func TestLiveRouteChecksIdentityAgainBeforeDecision(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	fault := errors.New("checkout changed during capture")
	capture := false
	observed := func(context.Context) (RouteCheckoutIdentity, error) {
		if capture {
			return id, fault
		}
		return id, nil
	}
	var ran bool
	_, err := route.Start(t.Context(), observed, func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		capture = true
		return decide(Witness{Profile: FullProfile}, func(context.Context, string, string, RouteOffer) error {
			ran = true
			return nil
		})
	})
	require.ErrorIs(t, err, fault)
	require.False(t, ran, "observation must succeed before launching a worker")
}

func TestLiveRouteCaptureSeesSuccessAfterCheckedSwitch(t *testing.T) {
	for _, lateFault := range []bool{false, true} {
		dir, id := liveRouteFixture(t)
		route := openTestLiveRoute(t, dir, id)
		stages := ownerTestStages(t, "package a", StageSearch, nil)
		var fault, decideErr error
		if lateFault {
			fault = errors.New("worker exit after final ACK")
		}
		diagnostic, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
			decideErr = decide(stages[0].Witness, liveTestStageWorker(stages, nil, func() error { return fault }))
			return decideErr
		})
		require.NoError(t, err)
		require.NoError(t, decideErr, "capture must observe the committed decision as successful")
		if lateFault {
			require.ErrorIs(t, diagnostic, fault)
		} else {
			require.NoError(t, diagnostic, "a successful checked switch needs no diagnostic")
		}
	}
}

func TestLiveRouteObserveRefusesDifferentIdentity(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	moved := id
	moved.Ref = "refs/heads/moved"
	require.ErrorIs(t, route.observe(t.Context(), liveRouteObservation(moved)), ErrStaleBase)
}
