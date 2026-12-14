package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func TestCheckedSearchAdmissionDoesNotInterceptOtherRequests(t *testing.T) {
	s, root := newSelectorBranchFixture(t)
	st, err := store_sqlite.Open(filepath.Join(t.TempDir(), "routes.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	seedViewCatalog(t, st, "graph-test-a", root, t.TempDir())
	base, found, err := st.Catalog().GetDedicatedGraph(t.Context(), "graph-test-a")
	require.NoError(t, err)
	require.True(t, found)
	base.RepoPrefix = "a"
	require.NoError(t, st.Catalog().UpsertDedicatedGraph(t.Context(), base))
	s.SetMaterializer(&graphview.Materializer{Store: st, Catalog: st.Catalog()})
	s.isRebuildSearchSelected = func(p string) bool { return p == root }
	pin := func(context.Context, string) (RebuildSnapshotPin, error) {
		return RebuildSnapshotPin{}, store_pebble.ErrNotPublished
	}
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	for _, tc := range []struct {
		name, tool   string
		held, opener bool
	}{
		{"held snapshot", "search_symbols", true, true},
		{"no checked opener", "search_symbols", false, false},
		{"ordinary leaf", "graph_stats", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.pinRebuildSearch = nil
			if tc.opener {
				s.pinRebuildSearch = pin
			}
			requestCtx := ctx
			if tc.held {
				requestCtx = context.WithValue(ctx, rebuildReadKey{}, &rebuildRead{})
			}
			var req mcp.CallToolRequest
			req.Params.Name = tc.tool
			req.Params.Arguments = map[string]any{"query": "Needle", "repo": "unknown"}
			h := s.wrapToolHandlerMode(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ordinary handler"), nil
			}, false)
			res, err := h(requestCtx, req)
			require.NoError(t, err)
			require.False(t, res.IsError, "%+v", res.Content)
		})
	}
}
