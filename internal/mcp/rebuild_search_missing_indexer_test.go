package mcp

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestSelectedProjectTouchRequiresRepositoryIndexer(t *testing.T) {
	s, _ := newSelectorBranchFixture(t)
	s.multiIndexer = nil
	s.isRebuildSearchSelected = func(string) bool { return true }
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"project": "project-a"}
	require.NotPanics(t, func() {
		require.False(t, s.searchTouchesRebuild(t.Context(), req, "Needle"))
	})
}
