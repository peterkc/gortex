package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMCPBudgetFallback(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 8, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	ctx := t.Context()
	// The native control compares all fields except the three live timing
	// values sampled on each graph_stats call.
	nativeStats := func() map[string]any {
		t.Helper()
		stats := rebuildWireJSONContext(t, ctx, srv, "graph_stats", map[string]any{"max_bytes": 0}, false)
		window, ok := stats["process_edit_window"].(map[string]any)
		require.True(t, ok)
		sample, ok := window["sample"].(map[string]any)
		require.True(t, ok)
		for _, key := range []string{"sample_started_seconds", "sample_finished_seconds", "cpu_seconds"} {
			require.Contains(t, sample, key)
			delete(sample, key)
		}
		return stats
	}
	native := nativeStats()
	args := map[string]any{"max_bytes": 0}
	bindRebuildCountFixture(srv, f, "")
	pinned := rebuildWireText(t, callToolFrame(t, srv, ctx, "graph_stats", args), false)
	require.Contains(t, pinned, `"index":{"profile":"default"}`)
	const minimal = `{"_truncated_by_budget":true,"freshness":{"pending":[],"stage":"search"},"index":{"profile":"default"}}`
	args["max_bytes"] = len(minimal)
	require.Equal(t, minimal, rebuildWireText(t, callToolFrame(t, srv, ctx, "graph_stats", args), false))
	args["max_bytes"] = len(minimal) - 1
	require.Equal(t, "freshness exceeds max_bytes", rebuildWireText(t, callToolFrame(t, srv, ctx, "graph_stats", args), true))
	srv.pinRebuildSnapshot = nil
	require.Equal(t, native, nativeStats())

	// A typed stage refusal is not cut down to a budget success or replaced
	// with a second error whose only cause is the output cap.
	pending := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageFileGraph, nil)
	bindRebuildCountFixture(srv, pending, "")
	const refusal = `{"data":{"need":"relations","published":"file_graph"},"error_code":"stage_pending","freshness":{"complete":false,"pending":["relations","contracts","derived","search"],"stage":"file_graph"},"message":"stage relations is pending (published through file_graph)"}`
	require.Equal(t, refusal, rebuildWireText(t, callToolFrame(t, srv, ctx, "graph_stats", map[string]any{"max_bytes": 1}), true))
}

func TestRebuildMCPBudgetRowsAndCapture(t *testing.T) {
	file := "repo/src/" + strings.Repeat("budget", 48) + ".go"
	f := stageRebuildProfileAtPath(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil, file)
	srv := rebuildFixtureServer(t, f, f.pin)
	args := map[string]any{"query": "ctx", "assist": "off", "format": "json", "max_bytes": 0}
	full := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "search_symbols", args), false)
	var uncut map[string]any
	require.NoError(t, json.Unmarshal([]byte(full), &uncut))
	fullIDs := rebuildResultIDs(t, uncut, "results")
	require.Len(t, fullIDs, 7)
	cap := len(full) - 1
	args["max_bytes"] = cap
	ctx := WithSessionID(t.Context(), "budget-capture")
	var got string
	for i := 1; i <= momentumReadThreshold; i++ {
		got = rebuildWireText(t, callToolFrame(t, srv, ctx, "search_symbols", args), false, i == momentumReadThreshold)
		require.LessOrEqual(t, len(got), cap)
	}
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &body))
	requireRebuildProfile(t, body, f.profile)
	ids := rebuildResultIDs(t, body, "results")
	require.NotEmpty(t, ids)
	require.Less(t, len(ids), len(fullIDs))
	// The Native search renderer drops tier 3 before the pinned rider is
	// fitted. It does not take a prefix of the uncapped ranking.
	var kept []string
	for _, id := range fullIDs {
		switch id {
		case "closure", "generic", "param":
		default:
			kept = append(kept, id)
		}
	}
	require.Equal(t, kept, ids)
	require.Equal(t, float64(3), body["_dropped_tier_3_results"])
	require.Equal(t, true, body[budgetTruncatedKey])
	require.GreaterOrEqual(t, len(got), minCapturedResponseBytes)
	recut := rebuildWireJSONContext(t, ctx, srv, "ctx_slice", nil, false)
	// The wire stays compact. The shared response buffer indents JSON for line operations.
	require.NotContains(t, got, "\n")
	var wantRecut bytes.Buffer
	require.NoError(t, json.Indent(&wantRecut, []byte(got), "", "  "))
	require.Equal(t, wantRecut.String(), recut["content"], "capture sees the fitted primary but not the momentum note")

	srv.NoteSessionToolPolicy("budget-facade", FacadeSurfaceVersion, "hide")
	facet := WithSessionID(t.Context(), "budget-facade")
	output := map[string]any{"format": "json", "max_bytes": cap}
	request := map[string]any{"operation": "symbols", "query": args["query"], "output": output}
	facade := rebuildWireText(t, callToolFrame(t, srv, facet, "search", request), false)
	require.LessOrEqual(t, len(facade), cap)
	require.Contains(t, facade, `"_truncated_by_budget":true`)
	request["max_bytes"] = 0 // The compatibility override wins over output.max_bytes.
	noCap := rebuildWireText(t, callToolFrame(t, srv, facet, "search", request), false)
	require.Greater(t, len(noCap), cap)
	delete(request, "max_bytes")
	const maxTokens = 320
	tokenCap := tokensToBytes(maxTokens)
	require.Less(t, tokenCap, cap, "the fixture must exercise the tighter token cap")
	request["max_tokens"] = maxTokens // Generic response shaping, not a search option.
	tokenFit := rebuildWireText(t, callToolFrame(t, srv, facet, "search", request), false)
	require.LessOrEqual(t, len(tokenFit), tokenCap)
	require.Contains(t, tokenFit, `"index":{"profile":"full"}`)
}

func TestRebuildBudgetPrefixReservation(t *testing.T) {
	const prefix = "stage=search pending=[] index.profile=default\n"
	rows := strings.Repeat("row\n", 40)
	const cap = 135
	req := makeReq("search_symbols", map[string]any{"max_bytes": cap, "compact": true})
	in := mcp.NewToolResultText(rows)
	result := fitRebuildPrefixedBudget(req, in, prefix, rows, false, nil, nil)
	got, ok := singleTextContent(result)
	require.True(t, ok)
	require.False(t, result.IsError)
	require.LessOrEqual(t, len(got), cap)
	require.Equal(t, prefix+trimTextToBudget(rows, cap-len(prefix)), got)
	require.Contains(t, got, "row\n")
	require.True(t, strings.HasSuffix(got, trimBudgetMarker))
}

func TestRebuildMCPBudgetFormats(t *testing.T) {
	file := "repo/src/" + strings.Repeat("budget", 35) + ".go"
	f := stageRebuildProfileAtPath(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil, file)
	srv := rebuildFixtureServer(t, f, f.pin)
	for _, format := range []string{"toon", "gcx", "compact"} {
		t.Run(format, func(t *testing.T) {
			args := map[string]any{"query": "ctx", "assist": "off", "max_bytes": 0}
			if format == "compact" {
				args["compact"] = true
			} else {
				args["format"] = format
			}
			ctx := WithSessionID(t.Context(), "budget-"+format)
			full := rebuildWireText(t, callToolFrame(t, srv, ctx, "search_symbols", args), false)
			header, _, ok := strings.Cut(full, "\n")
			require.True(t, ok)
			require.Contains(t, header, "index.profile=full")
			cap := len(full) - 1
			args["max_bytes"] = cap
			got := rebuildWireText(t, callToolFrame(t, srv, ctx, "search_symbols", args), false)
			require.LessOrEqual(t, len(got), cap)
			fittedHeader, data, ok := strings.Cut(got, "\n")
			require.True(t, ok)
			require.Equal(t, header, fittedHeader)
			switch format {
			case "toon":
				var rows map[string]any
				require.NoError(t, toon.Unmarshal([]byte(data), &rows))
				require.Equal(t, true, rows[budgetTruncatedKey])
				require.NotEmpty(t, rows["results"])
			case "gcx":
				require.Contains(t, data, "truncated_by_budget=true")
			default:
				require.True(t, strings.HasSuffix(data, trimBudgetMarker))
			}
		})
	}
}
