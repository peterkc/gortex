package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestSelectedSearchDistinguishesNativeAndUnattributedReads(t *testing.T) {
	var native *rebuildRead
	require.NotPanics(t, func() { require.False(t, native.selectedSearch(), "Native search has no checked read") })
	require.False(t, (&rebuildRead{}).selectedSearch(), "a fixture pin is not selected without a checkout prefix")
	read := &rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a"}}
	require.True(t, read.selectedSearch())
}

func TestRebuildSearchRequiresCheckoutDiscoveryAndRuntimeOptions(t *testing.T) {
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"query": "Needle", "repo": "a"}
	t.Run("no indexer", func(t *testing.T) {
		s := &Server{isRebuildSearchSelected: func(string) bool { return true }}
		require.NotPanics(t, func() {
			scope, err := s.resolveRebuildSearch(t.Context(), req)
			require.NoError(t, err)
			require.Empty(t, scope.root)
		})
	})
	t.Run("no selector", func(t *testing.T) {
		s, _ := newSelectorBranchFixture(t)
		require.NotPanics(t, func() { require.Empty(t, s.selectedSearchRootForCWD(t.Context(), "a")) })
	})
	t.Run("no checkout", func(t *testing.T) {
		s, root := newSelectorBranchFixture(t)
		t.Chdir(root)
		s.isRebuildSearchSelected = func(p string) bool { return p == root }
		require.Empty(t, s.selectedSearchRootForCWD(t.Context(), "a"), "process cwd is not a discovered request checkout")
	})
}

func TestServerKeepsIndependentRebuildSearchOptions(t *testing.T) {
	g := graph.New()
	s := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		PinRebuildSearch: func(_ context.Context, root string) (RebuildSnapshotPin, error) {
			return RebuildSnapshotPin{CheckoutRoot: root}, nil
		},
		IsRebuildSearchSelected: func(root string) bool { return root == "a" },
	})
	require.NotNil(t, s.pinRebuildSearch)
	pin, err := s.pinRebuildSearch(t.Context(), "a")
	require.NoError(t, err)
	require.Equal(t, "a", pin.CheckoutRoot)
	require.NotNil(t, s.isRebuildSearchSelected)
	require.True(t, s.isRebuildSearchSelected("a"))
	require.False(t, s.isRebuildSearchSelected("b"))
}

func TestSelectedLiteralRerankDoesNotColdLoadDefaultProvider(t *testing.T) {
	t.Setenv("GORTEX_POTION", "0") // Never require the optional external model.
	embedding.SetCodeEmbedderEnabled(false)
	embedding.SetCodeEmbedderEnabled(true)
	t.Cleanup(func() {
		embedding.SetCodeEmbedderEnabled(false)
		embedding.SetCodeEmbedderEnabled(true)
	})
	ctx := context.WithValue(t.Context(), rebuildReadKey{}, &rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a"}})
	require.NotPanics(t, func() {
		r := (&Server{}).buildSymbolRerankContext(ctx, "Needle", rerank.QueryClassSymbol)
		require.Nil(t, r.EmbedText, "the loaded-only path is cold")
		require.Nil(t, embedding.LoadedSharedCodeEmbedder(), "a literal search must not load a model")
	})
}
