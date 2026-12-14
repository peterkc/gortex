package store_pebble

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func TestLiveRouteRecoveryRequiresIDAndReceiptDigest(t *testing.T) {
	for _, tc := range []string{"no ID", "receipt digest"} {
		t.Run(tc, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
			row := ownerTestRow(t, &route.owner)
			h := route.serving.head
			if tc == "no ID" {
				b := readPublicationBinding(h.options.FS, h.directory)
				require.NotZero(t, b.id)
				b.id = PublicationID{}
				require.NoError(t, writePublicationBinding(h.options.FS, h.directory, b))
			} else {
				row.Publication.WitnessDigest[0] ^= 1
				require.NoError(t, route.owner.catalog.save(t.Context(), id.Root, row))
			}
			require.NoError(t, route.Stop())
			route = openTestLiveRoute(t, dir, id)
			var captured bool
			_, err := route.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
				captured = true
				return nil
			})
			require.False(t, captured, "only a verified publication may enter capture")
			if tc == "no ID" {
				require.ErrorIs(t, err, ErrPublicationWitness)
			} else {
				require.ErrorIs(t, err, ErrStaleBase)
			}
		})
	}
}

func TestLiveRoutePinPreservesWitnessReadFailureAndRefusesMissingID(t *testing.T) {
	for _, tc := range []string{"read error", "missing ID"} {
		t.Run(tc, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
			head := route.serving.head
			if tc == "read error" {
				require.NoError(t, head.db.Delete(publicationWitnessKey, pebble.Sync))
			} else {
				require.NoError(t, invalidatePublicationID(head.options.FS, head.directory))
			}
			snap, release, err := route.Pin(id)
			if release != nil {
				defer release()
			}
			if snap != nil {
				defer snap.Close()
			}
			if tc == "read error" {
				require.ErrorIs(t, err, ErrNotPublished, "preserve the witness read error")
			} else {
				require.ErrorIs(t, err, ErrPublicationWitness, "a decoded witness without an ID is not pinnable")
			}
			require.Nil(t, snap)
			require.Nil(t, release)
		})
	}
}
