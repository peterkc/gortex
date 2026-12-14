package mcp

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestRebuildSearchAllowsRepeatedRepoSelector(t *testing.T) {
	s, _ := newSelectorBranchFixture(t)
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"repo": "a"}
	require.NoError(t, s.validateRebuildSearchSelectors(req, "Needle repo:a"), "the inline repo agrees with the explicit repo")
}

func TestRebuildSearchAllowsRepeatedProjectSelector(t *testing.T) {
	s, _ := newSelectorBranchFixture(t)
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"project": "project-a"}
	require.NoError(t, s.validateRebuildSearchSelectors(req, "Needle project:project-a"), "the inline project agrees with the explicit project")
}
