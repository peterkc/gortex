package store_pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiveRouteFirstDecisionFailureIsPreserved(t *testing.T) {
	for _, returnDecision := range []bool{true, false} {
		dir, id := liveRouteFixture(t)
		route := openTestLiveRoute(t, dir, id)
		var ran bool
		_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
			err := decide(Witness{Profile: DefaultProfile}, func(context.Context, string, string, RouteOffer) error {
				ran = true
				return errors.New("an unsupported profile reached the worker")
			})
			if returnDecision {
				return err
			}
			return nil
		})
		require.False(t, ran, "refuse unsupported profiles before reserving a worker")
		require.True(t, errors.Is(err, ErrStaleBase), "capture cannot hide a failed decision: %v", err)
		if returnDecision {
			require.True(t, err == ErrStaleBase, "the decision error was already the capture error: %v", err)
		}
	}
}

func TestLiveRouteRejectsSecondDecisionBeforeWorker(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	var ran bool
	_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		require.ErrorIs(t, decide(Witness{Profile: DefaultProfile}, nil), ErrStaleBase)
		return decide(Witness{Profile: FullProfile}, func(context.Context, string, string, RouteOffer) error {
			ran = true
			return errors.New("the second decision reached a worker")
		})
	})
	require.False(t, ran, "only the first decision may start a worker")
	require.ErrorIs(t, err, ErrStaleBase)
}
