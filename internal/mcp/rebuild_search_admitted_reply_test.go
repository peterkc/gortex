package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestSelectedSearchAndContinuationReuseAdmittedScope(t *testing.T) {
	s, root, read := newRebuildParityServer(t, false)
	first := paritySearchFunction("a.go::Needle", "Needle", "a.go")
	second := paritySearchFunction("b.go::Needle", "Needle", "b.go")
	head := publishRebuildRankingSearch(t, []*graph.Node{first, second}, nil, map[string]string{first.ID: "Needle", second.ID: "Needle"})
	read.snapshot = head.OpenSnapshotWithPublicationID()
	t.Cleanup(func() { require.NoError(t, read.snapshot.Close()) })
	witness, pub, err := read.snapshot.PublicationWithID()
	require.NoError(t, err)
	read.witness, read.headID, read.checkout.CheckoutRoot = witness, hex.EncodeToString(pub[:]), root
	read.engine = s.engine.WithSnapshotSearch(t.Context(), read.snapshot)
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	ctx = context.WithValue(ctx, rebuildReadKey{}, read)
	ctx = context.WithValue(ctx, admittedSearchScopeKey{}, admittedSearchScope{root: root, resolved: ResolvedScope{Applied: "repo:a", RepoAllow: map[string]bool{"a": true}}})
	var req mcp.CallToolRequest
	req.Params.Name = "search_symbols"
	// Use a selector the Native resolver would refuse. The selected leaf receives
	// the checked scope in its context and must not re-resolve the raw selector.
	args := map[string]any{"query": "Needle", "scope": "no-such-scope", "limit": 1, "assist": "off", "format": "json"}
	req.Params.Arguments = args
	firstPage, err := s.handleSearchSymbols(ctx, req)
	require.NoError(t, err)
	require.False(t, firstPage.IsError, "%+v", firstPage.Content)
	var firstBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, firstPage.Content)), &firstBody))
	cursor, _ := firstBody["next_cursor"].(string)
	require.NotEmpty(t, cursor)
	args["cursor"] = cursor
	secondPage, err := s.handleSearchSymbols(ctx, req)
	require.NoError(t, err)
	require.False(t, secondPage.IsError, "%+v", secondPage.Content)
}
