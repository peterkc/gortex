package store_pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiveRouteRecoveryCannotInstallAfterFaultOrRevocation(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		dir, id := liveRouteFixture(t)
		initial := openTestLiveRoute(t, dir, id)
		startTestLiveRoute(t, initial, ownerTestStages(t, "package a", StageSearch, nil))
		locator := ownerTestRow(t, &initial.owner).Serving
		require.NoError(t, initial.Stop())
		route := openTestLiveRoute(t, dir, id)
		fault := errors.New("frozen inputs refused")
		route.verifyFrozen = func(context.Context, string, Witness) error {
			if revoked {
				// No serving handle exists during the recovery check.
				return route.Disable()
			}
			return fault
		}
		var capture bool
		_, err := route.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
			capture = true
			return nil
		})
		// In a regressed recovery, the spuriously installed handle is already
		// closed on the common error path. Do not close it twice in cleanup.
		installed := route.serving
		if installed != nil {
			route.serving = nil
			delete(route.heads, locator.Directory)
		}
		require.False(t, capture, "failed or revoked verification must not reach capture")
		if revoked {
			require.ErrorIs(t, err, ErrStaleBase)
		} else {
			require.ErrorIs(t, err, fault)
		}
		require.Nil(t, installed, "a refused recovery must not install its handle")
		h, _, openErr := route.owner.openExistingHead(locator)
		require.NoError(t, openErr, "a refused detached handle must release its DB lock")
		require.NoError(t, h.Close())
	}
}
