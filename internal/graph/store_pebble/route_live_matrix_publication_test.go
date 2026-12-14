package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
)

func TestLiveRouteChecksProfileAndIsolationAfterReceiptMatch(t *testing.T) {
	for _, tc := range []string{"wrong profile", "malformed isolation"} {
		t.Run(tc, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
			h := route.serving.head
			saved := ownerTestRow(t, &route.owner).Publication
			if tc == "wrong profile" {
				w, _, err := h.currentWitness()
				require.NoError(t, err)
				w.Profile = DefaultProfile
				raw, err := encodeWitness(w)
				require.NoError(t, err)
				require.NoError(t, h.db.Set(publicationWitnessKey, raw, pebble.Sync))
				saved.WitnessDigest, saved.Version = blake3.Sum256(raw), w.Version()
				h.installPublicationID(saved.WitnessDigest)
				_, err = route.checkPublication(t.Context(), h, saved)
				require.ErrorIs(t, err, ErrStaleBase, "matching receipt cannot make a Default head usable on a Full route")
			} else {
				require.NoError(t, h.db.Set([]byte{familyIsolation}, []byte("invalid"), pebble.Sync))
				snap := h.OpenSnapshot()
				w, err := snap.Publication()
				require.NoError(t, err)
				isolationErr := snap.verifyIsolationCoverage(t.Context(), w, nil)
				require.Error(t, isolationErr)
				rowsErr := verifyRouteRows(t.Context(), snap, w.Families)
				require.Error(t, rowsErr)
				require.NotEqual(t, rowsErr.Error(), isolationErr.Error())
				require.NoError(t, snap.Close())
				_, err = route.checkPublication(t.Context(), h, saved)
				require.EqualError(t, err, isolationErr.Error(), "the isolated coverage check must reject before the row audit")
			}
		})
	}
}
