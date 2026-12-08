package mcp

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMCPBudgetCursorProgress(t *testing.T) {
	file := "repo/src/" + strings.Repeat("budget", 48) + ".go"
	f := stageRebuildProfileAtPath(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil, file)
	srv := rebuildFixtureServer(t, f, f.pin)
	args := map[string]any{"query": "ctx", "assist": "off", "format": "json", "max_bytes": 0}
	full := rebuildWireJSON(t, srv, "search_symbols", args, false)
	order := rebuildResultIDs(t, full, "results")
	require.ElementsMatch(t, []string{"local", "middle", "seed", "tail", "closure", "generic", "param"}, order)
	require.NotContains(t, full, "next_cursor")
	native := rebuildFixtureServer(t, f, nil)
	nativeFull := rebuildWireJSON(t, native, "search_symbols", args, false)
	require.ElementsMatch(t, rebuildResultIDs(t, nativeFull, "results"), order)

	for _, cap := range []int{1836, 745, 1300} {
		t.Run(strconv.Itoa(cap), func(t *testing.T) {
			ctx := WithSessionID(t.Context(), "budget-cursor-"+strconv.Itoa(cap))
			request := maps.Clone(args)
			request["max_bytes"] = cap
			pending := slices.Clone(order)
			seen := map[string]bool{}
			for page := 1; len(pending) > 0; page++ {
				require.LessOrEqual(t, page, len(order), "a successful page must advance")
				frame := callToolFrame(t, srv, ctx, "search_symbols", request)
				var reply struct {
					Result struct {
						IsError bool `json:"isError"`
					} `json:"result"`
				}
				require.NoError(t, json.Unmarshal([]byte(frame), &reply))
				require.False(t, reply.Result.IsError, "page %d must advance: %s", page, frame)
				got := rebuildWireText(t, frame, false, page == momentumReadThreshold)
				require.LessOrEqual(t, len(got), cap, "bounded primary page %d", page)
				var body map[string]any
				require.NoError(t, json.Unmarshal([]byte(got), &body))
				requireRebuildProfile(t, body, f.profile)
				require.EqualValues(t, len(order), body["total"])
				ids := rebuildResultIDs(t, body, "results")
				require.NotEmpty(t, ids, "no empty cursor success on page %d", page)
				var orderedPage []string
				for _, id := range pending {
					if slices.Contains(ids, id) {
						orderedPage = append(orderedPage, id)
					}
				}
				require.Equal(t, orderedPage, ids, "no duplicate, unknown or reordered row within the page")
				if len(ids) < len(pending) {
					require.EqualValues(t, len(pending), body["_original_count_results"], "count the whole pre-fit window")
					require.Equal(t, true, body[budgetTruncatedKey])
					if returned, ok := body["_max_returned_results"]; ok {
						require.EqualValues(t, len(ids), returned)
					}
					for key, tierIDs := range map[string][]string{
						"_dropped_tier_3_results": {"closure", "generic", "param"},
						"_dropped_tier_2_results": {"local"},
					} {
						if dropped, ok := body[key]; ok {
							var deferred int
							for _, id := range tierIDs {
								if slices.Contains(pending, id) {
									require.NotContains(t, ids, id)
									deferred++
								}
							}
							require.EqualValues(t, deferred, dropped)
						}
					}
				}
				if cap == 1836 && page == 1 {
					require.EqualValues(t, 3, body["_dropped_tier_3_results"])
				}
				pending = slices.DeleteFunc(pending, func(id string) bool { return slices.Contains(ids, id) })
				if len(pending) == 0 {
					require.NotContains(t, body, "next_cursor")
					require.Equal(t, false, body["truncated"])
					if _, continuation := request["cursor"]; continuation {
						replay := rebuildWireText(t, callToolFrame(t, srv, ctx, "search_symbols", request), false)
						require.Equal(t, got, replay, "a retry replays the exact committed primary page")
					}
					break
				}
				require.Equal(t, true, body["truncated"])
				cursor, ok := body["next_cursor"].(string)
				require.True(t, ok, "deferred rows need a continuation: %v", pending)
				require.NotEmpty(t, cursor)
				require.LessOrEqual(t, len(cursor), 100, "the token contains an identity and page, not the rows")
				require.False(t, seen[cursor], "a new page advances to a new cursor")
				seen[cursor] = true
				request["cursor"] = cursor
				if page == 1 {
					wrong := maps.Clone(request)
					wrong["max_bytes"] = cap + 1
					refused := rebuildWireJSONContext(t, ctx, srv, "search_symbols", wrong, true)
					require.Contains(t, refused["message"], "query, scope, or view changed")
				}
			}
		})
	}
	args["max_bytes"] = 100
	refused := rebuildWireJSON(t, srv, "search_symbols", args, true)
	require.Contains(t, refused["message"], "budget cannot fit a row")
	require.NotContains(t, refused, "next_cursor")
}

func TestRebuildMCPBudgetNestedFinalCapture(t *testing.T) {
	file := "repo/src/" + strings.Repeat("budget", 48) + ".go"
	f := stageRebuildProfileAtPath(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil, file)
	srv := rebuildFixtureServer(t, f, f.pin)
	output := map[string]any{"format": "json", "max_bytes": 0}
	args := map[string]any{"operation": "symbols", "query": "ctx", "options": map[string]any{"limit": 6}, "output": output}
	const session = "budget-nested-final-capture"
	srv.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	ctx := WithSessionID(t.Context(), session)
	full := rebuildWireText(t, callToolFrame(t, srv, ctx, "search", args), false)
	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(full), &raw))
	requireRebuildProfile(t, raw, f.profile)
	ids := rebuildResultIDs(t, raw, "results")
	require.Len(t, ids, 6)
	// The uncapped leaf already needs a cursor due to limit=6. Removing only
	// the pinned rider reconstructs its exact body and keeps that cursor cost.
	require.NotEmpty(t, raw["next_cursor"])
	delete(raw, "freshness")
	delete(raw, "index")
	leaf, err := json.Marshal(raw)
	require.NoError(t, err)
	cap := len(leaf)
	require.Less(t, cap, len(full), "only adding the rider crosses the nested cap")
	output["max_bytes"] = cap
	var got string
	for read := 2; read <= momentumReadThreshold; read++ {
		got = rebuildWireText(t, callToolFrame(t, srv, ctx, "search", args), false, read == momentumReadThreshold)
		require.LessOrEqual(t, len(got), cap, "nested cap must include the pinned rider")
	}
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &body))
	requireRebuildProfile(t, body, f.profile)
	kept := slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		return id == "closure" || id == "generic" || id == "param"
	})
	require.Equal(t, kept, rebuildResultIDs(t, body, "results"))
	require.EqualValues(t, len(ids), body["_original_count_results"])
	require.EqualValues(t, len(ids)-len(kept), body["_dropped_tier_3_results"])
	require.Equal(t, true, body[budgetTruncatedKey])
	require.NotEmpty(t, body["next_cursor"])
	require.GreaterOrEqual(t, len(got), minCapturedResponseBytes)
	var want bytes.Buffer
	require.NoError(t, json.Indent(&want, []byte(got), "", "  "))
	recut := rebuildWireJSONContext(t, ctx, srv, "response", map[string]any{"operation": "slice"}, false)
	require.Equal(t, want.String(), recut["content"], "capture must store the fitted primary without momentum")
}

func TestRebuildMCPBudgetStripsDocsBeforeRows(t *testing.T) {
	read := &rebuildRead{witness: store_pebble.Witness{Stage: store_pebble.StageSearch, Profile: store_pebble.FullProfile}}
	first := graph.Node{ID: "first", Name: "First", Kind: graph.KindFunction, Meta: map[string]any{"doc": strings.Repeat("A long doc teaser. ", 12)}}
	second := graph.Node{ID: "second", Name: "Second", Kind: graph.KindFunction, Meta: map[string]any{"doc": strings.Repeat("Another long doc teaser. ", 12)}}
	payload := map[string]any{
		"results": []any{first.Brief(), second.Brief()}, "total": 2,
		"next_cursor": symbolCursor("fixture", 1),
	}
	positions := []int{0, 1}
	full, _, err := renderPinnedSymbolPage(makeReq("search_symbols", map[string]any{"max_bytes": 0}), read, payload, 2, false, positions)
	require.NoError(t, err)
	require.NotNil(t, full)
	fullText := toolResultText(full)
	require.Contains(t, fullText, `"doc":"A long doc teaser.`)
	require.Contains(t, fullText, `"doc":"Another long doc teaser.`)

	// The complete page just overflows. Removing the two Brief teasers
	// pays for the strip receipt without deferring any row.
	cap := len(fullText) - 1
	req := makeReq("search_symbols", map[string]any{"max_bytes": cap})
	fitted, kept, err := renderPinnedSymbolPage(req, read, payload, 2, false, positions)
	require.NoError(t, err)
	require.Equal(t, positions, kept, "strip the doc teasers before deferring a row")
	require.NotNil(t, fitted)
	got := toolResultText(fitted)
	require.LessOrEqual(t, len(got), cap)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &body))
	require.Equal(t, []string{"first", "second"}, rebuildResultIDs(t, body, "results"))
	require.Equal(t, []any{"doc"}, body["_meta_stripped"])
	require.Equal(t, true, body[budgetTruncatedKey])
	require.Equal(t, false, body["truncated"])
	require.NotContains(t, body, "next_cursor")
	require.NotContains(t, body, "_original_count_results")
	require.NotContains(t, got, `"doc":`)
}
