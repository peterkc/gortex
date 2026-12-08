package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"strings"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
)

// This ASCII token has the sealed validator's width, but cannot be a tag.
const rebuildSummaryTagReserve = "reserve-v1-" +
	"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"

type rebuildSummaryResultKey struct{}

type rebuildSummaryResult struct {
	leaf mcp.CallToolRequest
	read *rebuildRead
}

// Only the owning, admitted pilot read arms the reservation. Render the slot
// before the native and pin fits, so an equal-width tag cannot grow the reply.
func rebuildSummaryETag(ctx context.Context) string {
	if summary, _ := ctx.Value(rebuildSummaryResultKey{}).(*rebuildSummaryResult); summary != nil && summary.read != nil {
		return rebuildSummaryTagReserve
	}
	return ""
}

func finishRebuildSummaryJSON(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead, result map[string]any) (*mcp.CallToolResult, error) {
	fitted := fitNativeJSON(ctx, req, result)
	if obj, ok := fitted.(map[string]any); ok {
		// Keep the fitted rows typed: decoding the JSON again would reorder
		// struct fields and round integers above the float64 precision limit.
		withRider := maps.Clone(obj)
		withRider["freshness"] = read.freshnessFields(read.partial, read.coverage)
		withRider["index"] = map[string]any{"profile": string(read.witness.Profile)}
		body, err := json.Marshal(withRider)
		if budget := effectiveBudget(req); err == nil && (budget <= 0 || len(body) <= budget) {
			read.graphReplyRendered = true
			return mcp.NewToolResultText(string(body)), nil
		}
	}
	// Leave the late pin budget fit and minimal fallback to decoration.
	return mcp.NewToolResultJSON(fitted)
}

func (s *Server) finishRebuildSummaryResponse(ctx context.Context, tool string, res *mcp.CallToolResult, summary *rebuildSummaryResult) (*mcp.CallToolResult, error) {
	body, ok := singleTextContent(res)
	if !ok || res.IsError || isCompact(summary.leaf) {
		return s.finishSessionResponse(ctx, tool, res), nil
	}
	lo, hi, tag := rebuildSummaryTagSlot(body)
	if tag < 0 {
		// The existing minimal JSON budget fallback has no tag slot.
		return s.finishSessionResponse(ctx, tool, res), nil
	}
	primary, _ := mcp.AsTextContent(res.Content[0])
	// The fitted body with the slot removed is what capture and the validator
	// see. Keep every other byte, including the budget receipt and separators.
	primary.Text = body[:lo] + body[hi:]
	res.Content[0] = primary
	res = s.finishSessionResponse(ctx, tool, res)
	etag, hit, err := rebuildFileSummaryValidator(res, summary.leaf.GetString("if_none_match", ""))
	if err != nil {
		return nil, err
	}
	if hit {
		read := summary.read
		short, err := json.Marshal(map[string]any{
			"not_modified": true,
			"etag":         etag,
			"freshness":    read.freshnessFields(read.partial, read.coverage),
			"index":        map[string]any{"profile": read.witness.Profile},
		})
		if err != nil {
			return nil, err
		}
		// The conditional JSON envelope must obey the same cap, even when
		// replacing another format. If it cannot fit, keep the fitted body.
		if budget := effectiveBudget(summary.leaf); budget <= 0 || len(short) <= budget {
			primary.Text = string(short)
			res.Content[0] = primary
			return res, nil
		}
	}
	primary.Text = body[:tag] + etag + body[tag+len(rebuildSummaryTagReserve):]
	res.Content[0] = primary
	return res, nil
}

// Find the tag in the actual output format after fitting, not the requested
// format. TOON and GCX can both end up as JSON. Only structural tag positions
// count: an identically spelled value in a row is not the reserved slot.
func rebuildSummaryTagSlot(body string) (lo, hi, tag int) {
	switch {
	case strings.HasPrefix(body, "{"):
		dec := json.NewDecoder(strings.NewReader(body))
		if _, err := dec.Token(); err != nil {
			break
		}
		for dec.More() {
			start := int(dec.InputOffset())
			key, err := dec.Token()
			if err != nil {
				break
			}
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				break
			}
			if key != "etag" {
				continue
			}
			if string(value) != `"`+rebuildSummaryTagReserve+`"` {
				break
			}
			end := int(dec.InputOffset())
			tagAt := end - len(rebuildSummaryTagReserve) - 1
			// InputOffset includes the previous comma except at the first
			// property, where there may instead be a following comma.
			if start == 1 && end < len(body) && body[end] == ',' {
				end++
			}
			return start, end, tagAt
		}
	case strings.HasPrefix(body, wire.Tag):
		header, _, _ := strings.Cut(body, wire.RowSep)
		const key = " etag="
		const slot = key + rebuildSummaryTagReserve
		if i := strings.Index(header, slot); i >= 0 {
			if end := i + len(slot); end == len(header) || header[end] == ' ' {
				return i, end, i + len(key)
			}
		}
	default:
		const key = "etag: "
		const line = key + rebuildSummaryTagReserve
		var i int
		for row := range strings.SplitSeq(body, "\n") {
			if row == line {
				tagAt := i + len(key)
				end := i + len(line)
				if end < len(body) {
					end++ // Remove the line separator with the slot.
				} else if i > 0 {
					i--
				}
				return i, end, tagAt
			}
			i += len(row) + 1
		}
	}
	return 0, 0, -1
}
