package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"
)

func TestRebuildBudgetGCXRetainsFirstOriginalCount(t *testing.T) {
	const header = "GCX1 tool=search_symbols fields=id\n"
	const coverage = "checked fixture coverage"
	comment := wire.CommentPrefix + " " + coverage + wire.RowSep
	rows := make([]string, 7)
	for i := range rows {
		rows[i] = fmt.Sprintf("row-%d-%s\n", i, strings.Repeat("x", 96))
	}
	full := header + strings.Join(rows, "")
	const firstCount = "# truncated_by_budget=true original_rows=7 kept_rows=6\n"
	leafCap := len(header) + 6*len(rows[0]) + len(firstCount)
	leaf, cut := trimGCXBytes([]byte(full), leafCap)
	require.True(t, cut)
	require.Equal(t, header+strings.Join(rows[:6], "")+firstCount, string(leaf))
	// The first fit is already below the final cap. Only the added coverage
	// comment pushes it over, so the second fit must keep five complete rows.
	cap := len(leaf) + len(comment) - 1
	req := makeReq("search_symbols", map[string]any{"max_bytes": cap})
	res := mcp.NewToolResultText(string(leaf))
	got := fitRebuildGCXBudget(req, res, string(leaf), coverage, nil, nil)
	require.False(t, got.IsError)
	require.LessOrEqual(t, len(toolResultText(got)), cap)
	const secondCount = "# truncated_by_budget=true original_rows=7 kept_rows=5\n"
	want := header + comment + strings.Join(rows[:5], "") + secondCount
	require.Equal(t, want, toolResultText(got))

	t.Run("token_tail", func(t *testing.T) {
		const tokenTail = "# max_tokens=1000\n"
		args := map[string]any{"max_bytes": cap + len(tokenTail), "max_tokens": 1000}
		req := makeReq("search_symbols", args)
		withTokens := string(decorateTokenBudgetGCX(leaf, req))
		require.Equal(t, string(leaf)+tokenTail, withTokens)
		res := mcp.NewToolResultText(withTokens)
		got := fitRebuildGCXBudget(req, res, withTokens, coverage, nil, nil)
		require.False(t, got.IsError)
		require.LessOrEqual(t, len(toolResultText(got)), cap+len(tokenTail))
		require.Equal(t, want+tokenTail, toolResultText(got))
	})
}

func TestRebuildBudgetGCXRowFloorUsesFallback(t *testing.T) {
	const minimal = `{"_truncated_by_budget":true,"freshness":{"pending":[],"stage":"search"},"index":{"profile":"default"}}`
	const coverage = "checked"
	body := "GCX1 tool=search_symbols fields=id\n" + strings.Repeat("row", 40) + "\n"
	rider := map[string]any{"stage": "search", "pending": []string{}}
	index := map[string]any{"profile": "default"}
	res := mcp.NewToolResultText(body)
	for _, cap := range []int{len(minimal), len(minimal) - 1} {
		req := makeReq("search_symbols", map[string]any{"max_bytes": cap})
		got := fitRebuildGCXBudget(req, res, body, coverage, rider, index)
		if cap == len(minimal) {
			require.False(t, got.IsError)
			require.Equal(t, minimal, toolResultText(got))
		} else {
			require.True(t, got.IsError)
			require.Equal(t, "freshness exceeds max_bytes", toolResultText(got))
		}
	}
}

func TestRebuildBudgetAlignedLocalizationRows(t *testing.T) {
	rider := map[string]any{"stage": "search", "pending": []string{}}
	index := map[string]any{"profile": "default"}
	row0 := "path-0"
	row1 := strings.Repeat("x", 160)
	first := map[string]any{
		"files": []any{row0}, "symbols": []any{"id-0"}, "evidence": []any{"evidence-0"},
		"freshness": rider, "index": index, budgetTruncatedKey: true,
	}
	want, err := json.Marshal(first)
	require.NoError(t, err)
	obj := map[string]any{
		"files": []any{row0, row1}, "symbols": []any{"id-0", "id-1"}, "evidence": []any{"evidence-0", "evidence-1"},
		"freshness": rider, "index": index,
	}
	body, err := json.Marshal(obj)
	require.NoError(t, err)
	req := makeReq("explore", map[string]any{"localize": true, "max_bytes": len(want)})
	res := mcp.NewToolResultText(string(body))
	got := fitRebuildJSONBudget(req, res, body, obj, index)
	require.False(t, got.IsError)
	require.Equal(t, string(want), toolResultText(got))

	// A mismatched tuple has no valid aligned projection. Do not index the
	// short array or publish unpaired evidence to satisfy the cap.
	obj["files"], obj["symbols"], obj["evidence"] = []any{row0, row1}, []any{"id-0"}, []any{"evidence-0"}
	body, err = json.Marshal(obj)
	require.NoError(t, err)
	got = fitRebuildJSONBudget(req, res, body, obj, index)
	require.Equal(t, `{"_truncated_by_budget":true,"freshness":{"pending":[],"stage":"search"},"index":{"profile":"default"}}`, toolResultText(got))
}

// countRebuildFallbackRender is only in the minimal payload. It counts real
// encoder visits, without timing, allocation sampling or a production hook.
type countRebuildFallbackRender struct{ calls *int }

func (c countRebuildFallbackRender) MarshalJSON() ([]byte, error) {
	(*c.calls)++
	return []byte(`"default"`), nil
}

func TestRebuildBudgetFallbackRendersOnce(t *testing.T) {
	const minimal = `{"_truncated_by_budget":true,"freshness":{"pending":[],"stage":"search"},"index":{"profile":"default"}}`
	const prefix = "stage=search pending=[] index.profile=default\n"
	valid := "payload: " + strings.Repeat("x", 200) + "\n"
	invalid := "payload: \"" + strings.Repeat("x", 200) + "\n"
	var decoded map[string]any
	require.NoError(t, toon.Unmarshal([]byte(valid), &decoded))
	require.Error(t, toon.Unmarshal([]byte(invalid), &decoded))
	for _, toonBody := range []string{valid, invalid} {
		calls := 0
		res := mcp.NewToolResultText(toonBody)
		req := makeReq("search_symbols", map[string]any{"max_bytes": len(minimal)})
		rider := map[string]any{"stage": "search", "pending": []string{}}
		index := map[string]any{"profile": countRebuildFallbackRender{&calls}}
		got := fitRebuildPrefixedBudget(req, res, prefix, toonBody, true, rider, index)
		require.False(t, got.IsError)
		require.Equal(t, minimal, toolResultText(got))
		require.Equal(t, 1, calls, "only the single minimal fallback is encoded")
	}
}

func TestRebuildBudgetPrefixBelowMarkerUsesFallback(t *testing.T) {
	prefix := "stage=search " + strings.Repeat("reported coverage ", 20) + "\n"
	body := strings.Repeat("row\n", 100)
	cap := len(prefix) + len(trimBudgetMarker) - 1
	res := mcp.NewToolResultText(body)
	req := makeReq("search_symbols", map[string]any{"max_bytes": cap})
	got := fitRebuildPrefixedBudget(req, res, prefix, body, false,
		map[string]any{"stage": "search", "pending": []string{}}, map[string]any{"profile": "default"})
	require.False(t, got.IsError)
	require.Equal(t, `{"_truncated_by_budget":true,"freshness":{"pending":[],"stage":"search"},"index":{"profile":"default"}}`, toolResultText(got))
}

func TestRebuildBudgetTOONKeepsIntactRows(t *testing.T) {
	const prefix = "stage=search pending=[] index.profile=default\n"
	r0 := map[string]any{"id": "first", "path": strings.Repeat("long-first/", 8)}
	r1 := map[string]any{"id": "second", "path": strings.Repeat("long-second/", 20)}
	full, err := toon.Marshal(map[string]any{"results": []any{r0, r1}})
	require.NoError(t, err)
	want := map[string]any{
		"results": []any{r0}, budgetTruncatedKey: true, "_original_count_results": 2, "_max_returned_results": 1,
	}
	// The current row policy measures JSON shape; use that exact first-row
	// boundary and assert the emitted TOON still decodes to intact data.
	firstJSON, err := json.Marshal(want)
	require.NoError(t, err)
	firstTOON, err := toon.Marshal(want)
	require.NoError(t, err)
	cap := len(prefix) + max(len(firstJSON), len(firstTOON))
	res := mcp.NewToolResultText(string(full))
	req := makeReq("search_symbols", map[string]any{"max_bytes": cap})
	got := fitRebuildPrefixedBudget(req, res, prefix, string(full), true, nil, nil)
	require.False(t, got.IsError)
	require.LessOrEqual(t, len(toolResultText(got)), cap)
	text, ok := strings.CutPrefix(toolResultText(got), prefix)
	require.True(t, ok)
	var decoded map[string]any
	require.NoError(t, toon.Unmarshal([]byte(text), &decoded))
	asJSON, err := json.Marshal(decoded)
	require.NoError(t, err)
	require.JSONEq(t, string(firstJSON), string(asJSON))
}
