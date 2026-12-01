// W3 supported K3 no-environment test control. Disposable Product export.
package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestW3K3SupportedProductQueries(t *testing.T) {
	b := openContractOverlayFixture(t)
	ctx := t.Context()
	const id = "http::GET::/x"
	n := &graph.Node{ID: "routes.go::Route", Name: "Route", Kind: graph.KindFunction, FilePath: "routes.go", Language: "go"}
	b.AddNode(n)
	require.NoError(t, b.BeginRebuildContractOverlay(ctx, map[string]string{id: "routes.go"}))
	got := make(map[[2]string]any)
	require.NoError(t, b.w3K3PrivateQueries(ctx, func(tag, key string, value any) error {
		k := [2]string{tag, key}
		require.NotContains(t, got, k)
		got[k] = value
		return nil
	}))
	require.Equal(t, id, got[[2]string{"point", id}].(*graph.Node).ID)
	require.Len(t, got[[2]string{"name", id}], 1)
	require.Len(t, got[[2]string{"file", "routes.go"}], 2)
	require.Len(t, got[[2]string{"repo-language", ""}], 1)
	require.Empty(t, got[[2]string{"in", id}])
	require.Empty(t, got[[2]string{"out", id}])
	require.Nil(t, got[[2]string{"missing", "w3-k3-negative::never-admitted"}])
	require.Equal(t, 2, got[[2]string{"stats", ""}].(graph.GraphStats).TotalNodes)
	before := contractOverlayBytes(t, b)
	t.Setenv("W3_PRODUCT_CHILD", "")
	require.NoError(t, b.W3K3SupportedPrivate(ctx, "pre-framework-1"))
	require.Equal(t, before, contractOverlayBytes(t, b))
	// A stale reverse row must fail the query even when the primary scan is unchanged.
	fake := &graph.Edge{From: n.ID, To: id, Kind: graph.EdgeProvides, FilePath: "routes.go", Line: 2}
	primary := pendingEdgeKey(fake)
	require.NoError(t, b.pending.Set(pendingReverseKey(fake, primary), primary, pebble.NoSync))
	require.ErrorContains(t, b.w3K3PrivateQueries(ctx, func(string, string, any) error { return nil }), "reverse query lost edge")
}
