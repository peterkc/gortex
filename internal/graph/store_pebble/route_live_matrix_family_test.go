package store_pebble

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
)

func TestVerifyRouteRowsRequiresExactFamilyProof(t *testing.T) {
	empty := HeadDigest(blake3.Sum256(nil))
	value := []byte("logical row")
	firstKey, lastKey := []byte{0x40, 'a'}, []byte{0x41, 'z'}
	seal := func(key []byte) FamilyWitness {
		hash := blake3.New()
		writeWitnessRow(hash, key, value)
		return FamilyWitness{Family: key[0], Count: 1, Digest: HeadDigest(hash.Sum(nil))}
	}
	first, last := seal(firstKey), seal(lastKey)
	badTag := first
	badTag.Family++
	badCount := first
	badCount.Count++
	badDigest := first
	badDigest.Digest[0] ^= 1
	for _, tc := range []struct {
		name     string
		keys     [][]byte
		families []FamilyWitness
		wantErr  bool
	}{
		{name: "exact rows", keys: [][]byte{firstKey, lastKey}, families: []FamilyWitness{first, last}},
		{name: "one row", keys: [][]byte{firstKey}, families: []FamilyWitness{first}},
		{name: "empty prefix", keys: [][]byte{firstKey}, families: []FamilyWitness{{Family: 0x39, Digest: empty}, first}},
		{name: "empty stream", families: []FamilyWitness{{Family: 0x40, Digest: empty}}},
		{name: "nonempty prefix", keys: [][]byte{firstKey}, families: []FamilyWitness{{Family: 0x39, Count: 1, Digest: empty}, first}, wantErr: true},
		{name: "wrong prefix digest", keys: [][]byte{firstKey}, families: []FamilyWitness{{Family: 0x39, Digest: badDigest.Digest}, first}, wantErr: true},
		{name: "missing expected family", keys: [][]byte{firstKey}, wantErr: true},
		{name: "tag differs", keys: [][]byte{firstKey}, families: []FamilyWitness{badTag}, wantErr: true},
		{name: "count differs", keys: [][]byte{firstKey}, families: []FamilyWitness{badCount}, wantErr: true},
		{name: "digest differs", keys: [][]byte{firstKey}, families: []FamilyWitness{badDigest}, wantErr: true},
		{name: "middle digest differs", keys: [][]byte{firstKey, lastKey}, families: []FamilyWitness{badDigest, last}, wantErr: true},
		{name: "unexpected witness-like key", keys: [][]byte{{familyWitness, 'a'}}, wantErr: true},
		{name: "empty key", keys: [][]byte{{}}, wantErr: true},
		{name: "wrong trailing count", families: []FamilyWitness{{Family: 0x40, Count: 1, Digest: empty}}, wantErr: true},
		{name: "wrong second trailing digest", families: []FamilyWitness{{Family: 0x40, Digest: empty}, {Family: 0x41, Digest: badDigest.Digest}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := OpenHead(t.TempDir(), testHeadIncarnation, FullProfile)
			require.NoError(t, err)
			defer func() { require.NoError(t, h.Close()) }()
			// Inject the physical row stream directly. These fixtures include
			// disk corruption that publishing APIs correctly refuse to create.
			for _, key := range tc.keys {
				require.NoError(t, h.db.Set(key, value, pebble.Sync))
			}
			snap := h.OpenSnapshot()
			defer func() { require.NoError(t, snap.Close()) }()
			err = verifyRouteRows(t.Context(), snap, tc.families)
			if tc.wantErr {
				require.ErrorIs(t, err, errInvalidRecord, "reject a family proof that differs from the actual rows")
			} else {
				require.NoError(t, err, "accept an exact family proof")
			}
		})
	}
}

func TestVerifyRouteRowsReturnsScanCancellation(t *testing.T) {
	h, err := OpenHead(t.TempDir(), testHeadIncarnation, FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()
	snap := h.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, verifyRouteRows(ctx, snap, nil), context.Canceled)
}
