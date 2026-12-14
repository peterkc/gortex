package store_pebble

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestLiveRouteRevokeAccountsOnlyForItsOwnReferences(t *testing.T) {
	for _, tc := range []struct {
		name     string
		serving  bool
		stopping bool
	}{{"cold disable", false, false}, {"warm disable", true, false}, {"warm stop", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := &LiveRoute{writer: new(sync.Mutex)}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				require.NoError(t, route.enable(ctx, &routeActivation{cancel: cancel}))
				if tc.serving {
					route.serving = &liveRouteHead{refs: 2} // serving plus one retained reader
				}
				route.revoke(tc.stopping)
				joined := make(chan struct{})
				go func() { route.joined.Wait(); close(joined) }()
				synctest.Wait()
				joinedTooSoon := false
				select {
				case <-joined:
					joinedTooSoon = true
				default:
					route.joined.Done() // the activation is reaped now
				}
				synctest.Wait()
				leakedJoin := false
				select {
				case <-joined:
				default:
					leakedJoin = true
					route.joined.Done() // leave the bubble clean even for a leaked join
					<-joined
				}
				require.False(t, joinedTooSoon, "revocation must not finish a Start it did not register")
				require.False(t, leakedJoin, "revocation must not add an unmatched join reference")
				require.Nil(t, route.active, "revocation must detach the activation")
				require.ErrorIs(t, ctx.Err(), context.Canceled, "revocation must cancel the detached worker")
			})
		})
	}
}

func TestLiveRouteStopClosesCatalogOnce(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route, err := OpenLiveRoute(dir, id, func(context.Context, string, Witness) error { return nil })
	require.NoError(t, err)
	require.NoError(t, route.Stop())
	// Replace the closed handle with a live witness for duplicate Close.
	path := filepath.Join(t.TempDir(), "catalog")
	canary, err := openRouteCatalog(path)
	require.NoError(t, err)
	route.owner.catalog = canary
	stopErr := route.Stop()
	second, reopenErr := openRouteCatalog(path)
	if reopenErr == nil {
		require.NoError(t, second.Close())
	} else {
		require.NoError(t, canary.Close())
	}
	require.NoError(t, stopErr)
	require.Error(t, reopenErr, "a second Stop must not close any catalog")
}
