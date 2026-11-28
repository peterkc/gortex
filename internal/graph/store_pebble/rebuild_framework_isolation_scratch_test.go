package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func TestRebuildFrameworkIsolationOccupiedScratch(t *testing.T) {
	b, err := OpenBuild(t.TempDir(), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	key := keyStrings(rebuildVuexDispatchPrefix, "occupied")
	require.NoError(t, b.pending.Set(key, []byte("prior"), pebble.NoSync))
	p := rebuildFrameworkIsolation{b: b}
	err = p.scratch(t.Context(), rebuildVuexDispatchPrefix, func() error {
		t.Fatal("entered occupied scratch range")
		return nil
	})
	require.ErrorIs(t, err, errInvalidRecord)
	require.ErrorContains(t, err, "framework isolation scratch range occupied")
	got, err := pendingGet(b.pending, key, copyValue)
	require.NoError(t, err)
	require.Equal(t, []byte("prior"), got)
}
