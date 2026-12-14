package store_pebble

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func TestLiveRouteColdStartPreservesCatalogReadAndWriteFailures(t *testing.T) {
	for _, tc := range []string{"read", "write"} {
		t.Run(tc, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			fault := errors.New("cold catalog save failed")
			var readErr error
			if tc == "read" {
				require.NoError(t, route.owner.catalog.set(routeCatalogKey(id.Root), []byte("{"), pebble.Sync))
				_, readErr = route.owner.catalog.lookup(id.Root)
				require.Error(t, readErr)
			} else {
				route.owner.catalog.set = func([]byte, []byte, *pebble.WriteOptions) error { return fault }
			}
			var captured bool
			_, err := route.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
				captured = true
				return nil
			})
			require.False(t, captured, "a failed catalog read or write must stop before capture")
			if tc == "read" {
				require.EqualError(t, err, readErr.Error())
			} else {
				require.ErrorIs(t, err, fault)
			}
		})
	}
}

func TestLiveRouteRecoveryRequiresExactPersistedIdentity(t *testing.T) {
	for _, tc := range []string{"missing", "different"} {
		t.Run(tc, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			row := routeCheckout{Incarnation: testHeadIncarnation}
			if tc == "different" {
				wrong := id
				wrong.Ref = "refs/heads/different"
				row.Identity = &wrong
			}
			require.NoError(t, route.owner.catalog.save(t.Context(), id.Root, row))
			var captured bool
			_, err := route.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
				captured = true
				return nil
			})
			require.False(t, captured, "persisted identity must be proved before capture")
			require.ErrorIs(t, err, ErrStaleBase)
		})
	}
}

func TestLiveRouteRecoveryDoesNotRecreateMissingServingHead(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
	row := ownerTestRow(t, &route.owner)
	require.NoError(t, route.Stop())
	require.NoError(t, os.RemoveAll(row.Serving.Directory))
	opened := openTestLiveRoute(t, dir, id)
	var captured bool
	_, err := opened.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
		captured = true
		return nil
	})
	require.False(t, captured)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoDirExists(t, row.Serving.Directory)
}
