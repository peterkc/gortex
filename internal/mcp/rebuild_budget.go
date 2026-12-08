package mcp

import (
	"encoding/json"
	"maps"
	"strconv"
	"strings"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
	toon "github.com/toon-format/toon-go"
	"github.com/zzet/gortex/internal/respbudget"
)

func fitRebuildJSONBudget(req mcp.CallToolRequest, res *mcp.CallToolResult, body []byte, obj, index map[string]any) *mcp.CallToolResult {
	budget := effectiveBudget(req)
	if res.IsError || budget <= 0 || len(body) <= budget {
		return rebuildTextResult(res, string(body))
	}
	rider, _ := obj["freshness"].(map[string]any)
	fitted := obj
	if req.Params.Name == "explore" && req.GetBool("localize", false) {
		// The three arrays describe the same rows. Do not truncate them
		// independently or a localization would cite the wrong file.
		fitted = fitRebuildLocalizationRows(obj, budget)
	} else {
		respbudget.TrimObject(obj, budget)
	}
	if encoded, err := json.Marshal(fitted); fitted != nil && err == nil && len(encoded) <= budget {
		return rebuildTextResult(res, string(encoded))
	}
	return rebuildBudgetFallback(res, budget, rider, index)
}

func fitRebuildLocalizationRows(obj map[string]any, budget int) map[string]any {
	files, filesOK := obj["files"].([]any)
	symbols, symbolsOK := obj["symbols"].([]any)
	evidence, evidenceOK := obj["evidence"].([]any)
	if !filesOK || !symbolsOK || !evidenceOK || len(files) != len(symbols) || len(files) != len(evidence) {
		return nil
	}
	obj[budgetTruncatedKey] = true
	setRows := func(n int) {
		obj["files"], obj["symbols"], obj["evidence"] = files[:n], symbols[:n], evidence[:n]
	}
	lo, hi := 0, len(evidence)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		setRows(mid)
		if body, err := json.Marshal(obj); err == nil && len(body) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	setRows(lo)
	return obj
}

func fitRebuildGCXBudget(req mcp.CallToolRequest, res *mcp.CallToolResult, body, coverage string, rider, index map[string]any) *mcp.CallToolResult {
	var comment string
	if coverage != "" {
		comment = wire.CommentPrefix + " " + coverage + wire.RowSep
	}
	budget := effectiveBudget(req)
	if budget > 0 && len(body)+len(comment) > budget {
		rows, original, tokenTail := rebuildGCXFirstCut(body)
		available := budget - len(comment) - len(tokenTail)
		if available <= 0 {
			return rebuildBudgetFallback(res, budget, rider, index)
		}
		trimmed, didTrim := trimGCXBytesFromCount([]byte(rows), available, original)
		if len(trimmed) > available || (original > 0 && !didTrim) {
			return rebuildBudgetFallback(res, budget, rider, index)
		}
		body = string(trimmed) + tokenTail
	}
	if comment != "" {
		header, rows, _ := strings.Cut(body, wire.RowSep)
		body = header + wire.RowSep + comment + rows
	}
	return rebuildTextResult(res, body)
}

// rebuildGCXFirstCut separates the Native trimmer's trailing receipt. The
// late cut replaces it, rather than reporting survivors as original rows.
func rebuildGCXFirstCut(body string) (rows string, original int, tokenTail string) {
	const marker = "\n# truncated_by_budget=true original_rows="
	i := strings.LastIndex(body, marker)
	if i < 0 {
		return body, 0, ""
	}
	line, tail, ok := strings.Cut(body[i+len(marker):], "\n")
	originalText, keptText, hasKept := strings.Cut(line, " kept_rows=")
	count, err := strconv.Atoi(originalText)
	kept, keptErr := strconv.Atoi(keptText)
	if !ok || !hasKept || err != nil || keptErr != nil || count <= 0 || kept < 0 || kept > count ||
		(tail != "" && (!strings.HasPrefix(tail, "# max_tokens=") || strings.Count(tail, "\n") != 1)) {
		return body, 0, ""
	}
	return body[:i+1], count, tail
}

func fitRebuildPrefixedBudget(req mcp.CallToolRequest, res *mcp.CallToolResult, prefix, body string, isTOON bool, rider, index map[string]any) *mcp.CallToolResult {
	budget := effectiveBudget(req)
	if budget <= 0 || len(prefix)+len(body) <= budget {
		return rebuildTextResult(res, prefix+body)
	}
	available := budget - len(prefix)
	if available > 0 {
		switch {
		case isTOON:
			// Reserve the actual prefix before fitting rows. Reuse the Native
			// row fitter and re-encode; cutting bytes could tear a TOON table.
			var obj map[string]any
			if err := toon.Unmarshal([]byte(body), &obj); err == nil && obj != nil {
				obj[budgetTruncatedKey] = true
				if raw, err := json.Marshal(obj); err != nil || len(raw) > available {
					respbudget.TrimObject(obj, available)
				}
				if data, err := toon.Marshal(obj); err == nil && len(data) <= available {
					return rebuildTextResult(res, prefix+string(data))
				}
			}
		case req.GetString("format", "") == "mermaid" || req.GetString("format", "") == "dot":
			// The already-rendered diagram cannot safely be cut here.
		default:
			if available >= len(trimBudgetMarker) {
				return rebuildTextResult(res, prefix+trimTextToBudget(body, available))
			}
		}
	}
	return rebuildBudgetFallback(res, budget, rider, index)
}

func rebuildBudgetFallback(res *mcp.CallToolResult, budget int, rider, index map[string]any) *mcp.CallToolResult {
	// Match Native's minimal JSON, except the pinned profile is mandatory.
	minimalRider := maps.Clone(rider)
	delete(minimalRider, "pending_files")
	minimal := map[string]any{"freshness": minimalRider, "index": index, budgetTruncatedKey: true}
	if body, err := json.Marshal(minimal); err == nil && len(body) <= budget {
		return rebuildTextResult(res, string(body))
	}
	return mcp.NewToolResultError("freshness exceeds max_bytes")
}
