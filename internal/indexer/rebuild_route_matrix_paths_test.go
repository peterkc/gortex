package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestObserveRebuildCheckoutFailsBeforeGitForMissingRootOrMarker(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{filepath.Join(root, "missing"), root} {
		id, err := ObserveRebuildCheckout(t.Context(), path)
		require.Zero(t, id)
		require.ErrorIs(t, err, store_pebble.ErrStaleBase)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestObserveRebuildCheckoutRefusesGitSelectorOverride(t *testing.T) {
	t.Setenv("GIT_INDEX_FILE", "other-index")
	id, err := ObserveRebuildCheckout(t.Context(), t.TempDir())
	require.Zero(t, id)
	require.ErrorIs(t, err, errRebuildGitMembership)
	require.ErrorContains(t, err, "repository selector GIT_INDEX_FILE is set")
}

func TestVerifyRebuildFrozenInputsSkipsOnlyZeroDigest(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, VerifyRebuildFrozenInputs(t.Context(), dir, store_pebble.Witness{}))
	w := store_pebble.Witness{FrozenInputs: store_pebble.HeadDigest{1}}
	require.ErrorIs(t, VerifyRebuildFrozenInputs(t.Context(), dir, w), os.ErrNotExist)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, VerifyRebuildFrozenInputs(ctx, dir, store_pebble.Witness{}), context.Canceled)
}
