package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func rebuildSummaryPrimary(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	body, ok := singleTextContent(res)
	require.True(t, ok)
	require.False(t, res.IsError, body)
	return body
}

func rebuildSummaryJSON(t *testing.T, body string) map[string]any {
	t.Helper()
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &result))
	return result
}

func rebuildSummaryTestPilot(t *testing.T) *Server {
	t.Helper()
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	return usageWirePilotServer(t, publishMVPUsageFixture(t, summaryWireFacts(), store_pebble.FullProfile))
}

func TestRebuildMVPFileSummaryTaggedFormats(t *testing.T) {
	srv := rebuildSummaryTestPilot(t)
	var rawJSONTag any
	for _, tool := range []string{"get_file_summary", "read"} {
		for _, format := range []string{"json", "toon", "gcx"} {
			t.Run(tool+"/"+format, func(t *testing.T) {
				args := map[string]any{"path": summaryWirePath, "format": format, "max_bytes": 0, "fields": "id"}
				opts := args
				ctx := WithSessionID(t.Context(), t.Name())
				if tool == "read" {
					srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
					delete(opts, "path")
					args = map[string]any{"operation": "summary", "target": map[string]any{"file": summaryWirePath}, "output": opts}
				}
				call := func() *mcp.CallToolResult { return callEditOperationFrame(t, srv, ctx, tool, args) }
				if tool == "read" && format == "json" {
					opts["if_none_match"] = rawJSONTag
				}
				full := call()
				body := rebuildSummaryPrimary(t, full)
				var tag any
				switch format {
				case "json":
					obj := rebuildSummaryJSON(t, body)
					require.ElementsMatch(t, []any{map[string]any{"id": summaryWirePath + "::Target"}, map[string]any{"id": summaryWirePath + "::caller"}}, obj["nodes"], body)
					tag = obj["etag"]
					if tool == "read" {
						require.NotEqual(t, rawJSONTag, tag, "the facade identity is part of the validator")
					} else {
						rawJSONTag = tag
					}
				case "toon":
					prefix, rows, ok := strings.Cut(body, "\n")
					require.True(t, ok, body)
					require.Contains(t, prefix, "stage=contracts")
					var obj map[string]any
					require.NoError(t, toon.Unmarshal([]byte(rows), &obj))
					require.Contains(t, rows, "nodes[2]{id}:")
					tag = obj["etag"]
				case "gcx":
					dec := wire.NewDecoder(strings.NewReader(body))
					head, err := dec.Header()
					require.NoError(t, err)
					require.Equal(t, "2", head.Meta["total_nodes"])
					require.Equal(t, 1, strings.Count(body, " etag="))
					var ids []string
					for range 2 {
						row, err := dec.NextRow()
						require.NoError(t, err)
						ids = append(ids, row["id"])
					}
					require.ElementsMatch(t, []string{summaryWirePath + "::Target", summaryWirePath + "::caller"}, ids)
					tag = head.Meta["etag"]
				}
				require.Regexp(t, `^summary-v1-[0-9a-f]{64}$`, tag)
				if tool == "read" {
					require.NotNil(t, full.Meta)
					require.Contains(t, full.Meta.AdditionalFields, "gortex_facade")
				}
				opts["if_none_match"] = tag
				hit := call()
				short := rebuildSummaryJSON(t, rebuildSummaryPrimary(t, hit))
				require.Equal(t, true, short["not_modified"])
				require.Equal(t, tag, short["etag"])
				require.Equal(t, "contracts", short["freshness"].(map[string]any)["stage"])
				require.Equal(t, full.Meta, hit.Meta)
				require.NotContains(t, short, "nodes")
			})
		}
	}
}

func TestRebuildMVPFileSummaryMomentumRiderMiss(t *testing.T) {
	srv := rebuildSummaryTestPilot(t)
	ctx := WithSessionID(t.Context(), t.Name())
	args := map[string]any{"path": summaryWirePath, "format": "json", "max_bytes": 0}
	call := func() *mcp.CallToolResult { return callEditOperationFrame(t, srv, ctx, "get_file_summary", args) }
	first := call()
	before := rebuildSummaryJSON(t, rebuildSummaryPrimary(t, first))
	require.Len(t, first.Content, 1)
	tag := before["etag"]
	require.Regexp(t, `^summary-v1-[0-9a-f]{64}$`, tag)
	args["if_none_match"] = tag
	for i := 2; i < momentumReadThreshold; i++ {
		hit := call()
		require.Len(t, hit.Content, 1)
		require.Equal(t, true, rebuildSummaryJSON(t, rebuildSummaryPrimary(t, hit))["not_modified"])
	}
	changed := call()
	after := rebuildSummaryJSON(t, rebuildSummaryPrimary(t, changed))
	require.Len(t, changed.Content, 2)
	note, ok := mcp.AsTextContent(changed.Content[1])
	require.True(t, ok)
	require.Equal(t, momentumNote(momentumReadThreshold), note.Text)
	require.NotContains(t, after, "not_modified")
	require.NotEqual(t, tag, after["etag"])
	delete(before, "etag")
	delete(after, "etag")
	require.Equal(t, before, after, "only the real session rider changed")
}

func TestRebuildMVPFileSummaryTightBudgetAndUntaggedReplies(t *testing.T) {
	srv := rebuildSummaryTestPilot(t)
	ctx := WithSessionID(t.Context(), t.Name())
	args := map[string]any{"path": summaryWirePath, "format": "json", "max_bytes": 0}
	call := func() string {
		return rebuildSummaryPrimary(t, callEditOperationFrame(t, srv, ctx, "get_file_summary", args))
	}
	full := call()
	obj := rebuildSummaryJSON(t, full)
	fullTag := obj["etag"]
	require.Regexp(t, `^summary-v1-[0-9a-f]{64}$`, fullTag)
	delete(obj, "etag")
	tagFree, err := json.Marshal(obj)
	require.NoError(t, err)
	capBytes := len(full) - 1
	require.LessOrEqual(t, len(tagFree), capBytes, "the same cap fits the untagged full body")
	args["max_bytes"] = capBytes
	args["if_none_match"] = fullTag
	fitted := call()
	require.LessOrEqual(t, len(fitted), capBytes)
	cut := rebuildSummaryJSON(t, fitted)
	require.Equal(t, true, cut[budgetTruncatedKey])
	require.Regexp(t, `^summary-v1-[0-9a-f]{64}$`, cut["etag"])
	require.NotEqual(t, fullTag, cut["etag"])
	args["if_none_match"] = cut["etag"]
	require.Equal(t, true, rebuildSummaryJSON(t, call())["not_modified"])

	args["if_none_match"] = fullTag
	args["max_bytes"] = 0
	args["compact"] = true
	compact := call()
	prefix, rows, ok := strings.Cut(compact, "\n")
	require.True(t, ok, compact)
	require.Contains(t, prefix, "stage=contracts")
	require.Contains(t, rows, "function Target "+summaryWirePath+":1\n")
	require.Contains(t, rows, "function caller "+summaryWirePath+":2\n")
	require.NotContains(t, compact, "etag")
	require.NotContains(t, compact, "not_modified")
	delete(args, "compact")
	minimal, err := json.Marshal(map[string]any{
		budgetTruncatedKey: true,
		"freshness":        obj["freshness"],
		"index":            obj["index"],
	})
	require.NoError(t, err)
	args["max_bytes"] = len(minimal)
	require.Equal(t, string(minimal), call(), "the minimal fallback never advertises or reuses a tag")
}

func TestRebuildFileSummaryTagSlotIgnoresNestedFields(t *testing.T) {
	reserved := rebuildSummaryTagReserve
	for _, tc := range []struct{ before, after string }{
		{`{"etag":"` + reserved + `","nodes":[]}`, `{"nodes":[]}`},
		{`{"edges":[{"etag":"` + reserved + `"}],"etag":"` + reserved + `","nodes":[]}`, `{"edges":[{"etag":"` + reserved + `"}],"nodes":[]}`},
		{`{"nodes":[],"etag":"` + reserved + `"}`, `{"nodes":[]}`},
		{"stage=contracts\nobj:\n  etag: " + reserved + "\netag: " + reserved, "stage=contracts\nobj:\n  etag: " + reserved},
		{"stage=contracts\netag: " + reserved + "\nnodes[0]:", "stage=contracts\nnodes[0]:"},
	} {
		lo, hi, tag := rebuildSummaryTagSlot(tc.before)
		require.GreaterOrEqual(t, tag, lo, tc.before)
		require.Equal(t, reserved, tc.before[tag:tag+len(reserved)])
		require.Equal(t, tc.after, tc.before[:lo]+tc.before[hi:])
	}
}
