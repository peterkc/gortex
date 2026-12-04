package store_pebble

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildPlaceholderClaimAbsentSeeksPending(t *testing.T) {
	// The census now lives only in pending. A miss seeks its empty prefix
	// and must not commit even an empty batch or touch a different site.
	dir := filepath.Join(t.TempDir(), "pending")
	db, err := pebble.Open(dir, pendingOptions(nil))
	require.NoError(t, err)
	site := placeholderSite("unresolved::present", "f.go", 1)
	edge := &graph.Edge{From: "unresolved::present", To: "arg", Kind: graph.EdgeArgOf, FilePath: "f.go", Line: 1}
	key := append(site, pendingEdgeKey(edge)...)
	require.NoError(t, db.Set(key, nil, pebble.NoSync))
	require.NoError(t, db.Flush())
	require.NoError(t, db.Close())
	opts := pendingOptions(nil)
	opts.ErrorIfExists = false
	opts.ReadOnly = true
	db, err = pebble.Open(dir, opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	b := &BuildStore{pending: db}
	p := &RebuildPlaceholderSources{build: b}
	want := placeholderLookupRows(t, b, placeholderSites)
	require.Len(t, want, 1)
	require.Equal(t, key, want[0].key)
	rp := graph.PlaceholderRepoint{OldFrom: "unresolved::absent", NewFrom: "winner", FilePath: "f.go", Line: 1}
	require.NoError(t, p.claim(t.Context(), rp))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, p.claim(ctx, rp), context.Canceled)
	require.Equal(t, map[string]struct{}{string(site): {}}, placeholderLookupSiteKeys(t, b))
	require.Equal(t, want, placeholderLookupRows(t, b, placeholderSites))
	require.Empty(t, placeholderMoveRows(t, p))
	require.Zero(t, p.stats)
}
