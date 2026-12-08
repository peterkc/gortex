package mcp

import (
	"encoding/json"
	"maps"
	"slices"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// renderPinnedSymbolPage fits the complete JSON page and returns the exact
// positions the sequence may commit. A tier drop defers rows rather than consuming them.
func renderPinnedSymbolPage(req mcplib.CallToolRequest, read *rebuildRead, payload map[string]any, pending int, more bool, positions []int) (*mcplib.CallToolResult, []int, error) {
	payload = applyFieldsFilter(payload, parseFields(req.GetString("fields", ""))).(map[string]any)
	payload["freshness"] = read.freshnessFields(read.partial || read.nameOnly || read.manifestOnly, read.coverage)
	payload["index"] = map[string]any{"profile": string(read.witness.Profile)}
	rows := payload["results"].([]any)
	ranks, _ := payload["rerank"].([]any)
	cursor := payload["next_cursor"]
	budget := effectiveBudget(req)

	var stripped []string
	try := func(kept []int, dropped [4]int, tailCut bool) (*mcplib.CallToolResult, error) {
		trial := maps.Clone(payload)
		trial["truncated"] = pending > len(kept) || more
		if trial["truncated"] == true {
			trial["next_cursor"] = cursor
		} else {
			delete(trial, "next_cursor")
		}
		shown := make([]any, 0, len(kept))
		var shownRanks []any
		for _, pos := range kept {
			shown = append(shown, rows[pos])
			if pos < len(ranks) && ranks[pos] != nil {
				shownRanks = append(shownRanks, ranks[pos])
			}
		}
		trial["results"] = shown
		if len(shownRanks) > 0 {
			trial["rerank"] = shownRanks
		} else {
			delete(trial, "rerank")
		}
		if len(stripped) > 0 || len(kept) < len(rows) {
			trial[budgetTruncatedKey] = true
			if len(stripped) > 0 {
				trial["_meta_stripped"] = stripped
			}
			if len(kept) < len(rows) {
				trial["_original_count_results"] = len(rows)
			}
			if dropped[3] > 0 {
				trial["_dropped_tier_3_results"] = dropped[3]
			}
			if dropped[2] > 0 {
				trial["_dropped_tier_2_results"] = dropped[2]
			}
			if tailCut {
				trial["_max_returned_results"] = len(kept)
			}
			decorateTokenBudgetJSON(trial, req)
		}
		body, err := json.Marshal(trial)
		if err != nil || budget > 0 && len(body) > budget {
			return nil, err
		}
		return mcplib.NewToolResultText(string(body)), nil
	}

	var dropped [4]int
	result, err := try(positions, dropped, false)
	if result != nil || err != nil {
		return result, positions, err
	}

	// Use the Native search priorities, keeping position order within each
	// trial. The page fitter must never commit an empty budget cut.
	shape := degradeShapes["search_symbols"]
	for _, raw := range rows {
		row := raw.(map[string]any)
		for _, key := range shape.MetaStrip {
			if _, ok := row[key]; ok {
				delete(row, key)
				stripped = shape.MetaStrip
			}
		}
	}
	if len(stripped) > 0 {
		result, err := try(positions, dropped, false)
		if result != nil || err != nil {
			return result, positions, err
		}
	}
	kept := positions
	for tier := 3; tier >= 2; tier-- {
		next := slices.DeleteFunc(slices.Clone(kept), func(pos int) bool {
			return shape.TierFunc(rows[pos].(map[string]any)) >= tier
		})
		if len(next) == 0 || len(next) == len(kept) {
			continue
		}
		dropped[tier] = len(kept) - len(next)
		kept = next
		result, err := try(kept, dropped, false)
		if result != nil || err != nil {
			return result, kept, err
		}
	}
	lo, hi := 0, len(kept)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		trial, err := try(kept[:mid], dropped, true)
		if err != nil {
			return nil, nil, err
		}
		if trial != nil {
			lo, result = mid, trial
		} else {
			hi = mid - 1
		}
	}
	if result != nil {
		return result, kept[:lo], nil
	}
	// The preferred prefix may not fit, but a shorter row could. Do not
	// stamp tier-drop counts on a trial that does not apply a tier filter.
	if len(rows) > 1 {
		for _, pos := range positions {
			one := []int{pos}
			result, err := try(one, [4]int{}, true)
			if result != nil || err != nil {
				return result, one, err
			}
		}
	}
	return nil, nil, nil
}
