package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestNativeMarkerRankedExploreFinalBody(t *testing.T) {
	s, repos := relationMarkerFixture(t)
	backend := newOrderedBackend()
	backend.putDefault(repos["a"][1].ID)
	s.engine.SetSearch(backend)
	s.engine.SetRerank(nil)
	req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "explore", Arguments: map[string]any{
		"task": "Locate Target", "repo": "*", "format": "text", "max_symbols": 1,
	}}}
	for _, kind := range []string{"unchanged", "warming", "freshness_cut"} {
		t.Run(kind, func(t *testing.T) {
			ctx, pending := captureNativeMarkerReply(t.Context(), "explore")
			reply, err := s.handleExplore(ctx, req)
			require.NoError(t, err)
			require.False(t, reply.IsError)
			original, ok := singleTextContent(reply)
			require.True(t, ok)
			require.Contains(t, original, repos["a"][1].ID)
			require.NotContains(t, original, "index_backend")
			switch kind {
			case "warming":
				reply = decorateResultWithWarming(reply, warmupEnvelope{Warming: true, Phase: "backfill", PartialResults: true})
			case "freshness_cut":
				reply = renderFreshnessLine(reply, map[string]any{"graph_freshness": "pending", "freshness_scope": "relations"})
				ctx = context.WithValue(ctx, toolFreshnessBudgetKey{}, len("relations: pending (1 files)\n")+len(trimBudgetMarker))
				reply = fitToolFreshnessBudget(ctx, req, reply)
			}
			require.False(t, reply.IsError)
			expected, ok := singleTextContent(reply)
			require.True(t, ok)
			switch kind {
			case "unchanged":
				expected = "index_backend: native\n" + original
			case "warming":
				var envelope struct {
					Warming map[string]any
					Results string
				}
				require.NoError(t, json.Unmarshal([]byte(expected), &envelope))
				require.Equal(t, true, envelope.Warming["warming"])
				require.Equal(t, original, envelope.Results)
			case "freshness_cut":
				require.Contains(t, expected, "relations: pending (1 files)\n")
				require.NotContains(t, expected, repos["a"][1].ID)
			}
			got, ok := singleTextContent(pending.finish(ctx, reply))
			require.True(t, ok)
			require.Equal(t, expected, got)
		})
	}
}
