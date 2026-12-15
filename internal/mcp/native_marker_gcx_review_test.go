package mcp

import (
	"context"
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graphview"
)

func TestNativeMarkerSymbolsGCXContractProseDoesNotWitnessTrimmedRow(t *testing.T) {
	s, byRepo := relationMarkerFixture(t)
	a, b := byRepo["a"][1], byRepo["b"][1]
	// Leave room for the actual contract warning below the cap that cuts A.
	a.Meta["signature"] = "func Target() " + strings.Repeat("x", 256)
	backend := newOrderedBackend()
	backend.put("needle", b.ID, a.ID)
	s.engine.SetSearch(backend)
	s.engine.SetRerank(nil)

	request := func(cap int) mcplib.CallToolRequest {
		return mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "search_symbols", Arguments: map[string]any{
			"query": "needle", "repo": "*", "format": "gcx", "limit": 2, "max_bytes": cap,
		}}}
	}
	body := func(res *mcplib.CallToolResult) string {
		t.Helper()
		require.False(t, res.IsError)
		text, ok := singleTextContent(res)
		require.True(t, ok)
		return text
	}
	rowIDs := func(text string) []string {
		t.Helper()
		rows, err := wire.NewDecoder(strings.NewReader(text)).All()
		require.NoError(t, err)
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row["id"])
		}
		return ids
	}
	ctx, pending := captureNativeMarkerReply(t.Context(), "search_symbols")
	full, err := s.handleSearchSymbols(ctx, request(0))
	require.NoError(t, err)
	fullBody := body(full)
	require.Equal(t, []string{b.ID, a.ID}, rowIDs(fullBody))
	require.Contains(t, body(pending.finish(ctx, full)), " index_backend=native\n")

	ctx, pending = captureNativeMarkerReply(t.Context(), "search_symbols")
	ctx = context.WithValue(ctx, contractConsumerContextKey{}, &contractConsumerStatus{consulted: true, state: graphview.StateIncomplete})
	cap := len(fullBody) - 1
	req := request(cap)
	fitted, err := s.handleSearchSymbols(ctx, req)
	require.NoError(t, err)
	require.Equal(t, []string{b.ID}, rowIDs(body(fitted)))
	require.Contains(t, body(fitted), "truncated_by_budget=true")
	served := decorateContractConsumerResult(ctx, fitted)
	servedBody := body(served)
	require.Contains(t, servedBody, "Contract analysis is rebuilding")
	require.LessOrEqual(t, len(servedBody), cap)
	require.Equal(t, servedBody, body(pending.finish(ctx, served)), "contract prose must not witness the trimmed selected symbol")
}
