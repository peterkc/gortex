package mcp

import (
	"maps"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestRebuildFileSummaryValidatorDependentOnlyChange(t *testing.T) {
	const path = "pkg/foo.go"
	const importer = "pkg/user.go"
	s := newTestServer(t)
	s.engine = query.NewEngine(s.graph)
	for _, file := range []string{path, importer} {
		s.graph.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: file, FilePath: file})
	}
	args := map[string]any{"path": path, "format": "json", "max_bytes": 0}
	read := func() (map[string]any, string) {
		obj := unmarshalResult(t, callHandler(t, s.handleGetFileSummary, args))
		etag, ok := obj["etag"].(string)
		require.True(t, ok && etag != "")
		delete(obj, "etag") // Remove only the pre-existing Native validator.
		return obj, etag
	}
	validate := func(obj map[string]any, previous string) (string, bool) {
		result, err := mcp.NewToolResultJSON(obj)
		require.NoError(t, err)
		etag, hit, err := rebuildFileSummaryValidator(result, previous)
		require.NoError(t, err)
		return etag, hit
	}

	before, nativeETag := read()
	require.NotContains(t, before, "dependents")
	require.NotContains(t, before, "dependents_header")
	etag, hit := validate(before, "")
	require.NotEmpty(t, etag)
	require.False(t, hit)
	_, hit = validate(before, nativeETag)
	require.False(t, hit, "a Native ETag is not a pinned summary validator")
	same, _ := read()
	replayed, hit := validate(same, etag)
	require.Equal(t, etag, replayed)
	require.True(t, hit)

	s.graph.AddEdge(&graph.Edge{From: importer, To: path, Kind: graph.EdgeImports})
	after, updatedNativeETag := read()
	require.Equal(t, []any{importer}, after["dependents"])
	require.Equal(t, "↑ 1 file imports this file: pkg/user.go", after["dependents_header"])
	withoutDependents := maps.Clone(after)
	delete(withoutDependents, "dependents")
	delete(withoutDependents, "dependents_header")
	require.Equal(t, before, withoutDependents)

	// The unchanged BASE handler still takes the old structural shortcut.
	require.Equal(t, nativeETag, updatedNativeETag)
	legacy := maps.Clone(args)
	legacy["if_none_match"] = nativeETag
	require.Equal(t, map[string]any{"etag": nativeETag, "not_modified": true},
		unmarshalResult(t, callHandler(t, s.handleGetFileSummary, legacy)))

	updated, hit := validate(after, etag)
	require.NotEqual(t, etag, updated)
	require.False(t, hit)
}

func TestRebuildFileSummaryValidatorRenderedFormats(t *testing.T) {
	summary := func(sig string) *query.SubGraph {
		return &query.SubGraph{TotalNodes: 1, Nodes: []*graph.Node{{
			ID: "demo.go::Size", Kind: graph.KindFunction, Name: "Size",
			FilePath: "demo.go", StartLine: 3, EndLine: 3,
			Meta: map[string]any{"signature": sig},
		}}}
	}
	before, after := summary("func Size() int"), summary("func Size() uint")
	require.Equal(t, etagSubGraph(before), etagSubGraph(after), "the signature changes without moving the symbol")

	render := func(sg *query.SubGraph, format, fields string) *mcp.CallToolResult {
		switch format {
		case "gcx":
			body, err := encodeFileSummary(sg, "")
			require.NoError(t, err)
			return mcp.NewToolResultText(string(body))
		case "compact":
			return mcp.NewToolResultText(compactSubGraph(sg))
		}
		obj := applyFieldsFilter(map[string]any{"nodes": sg.Nodes}, parseFields(fields))
		if format == "toon" {
			res, err := returnTOON(obj)
			require.NoError(t, err)
			return res
		}
		res, err := mcp.NewToolResultJSON(obj)
		require.NoError(t, err)
		return res
	}
	etag, _, err := rebuildFileSummaryValidator(render(before, "json", "id"), "")
	require.NoError(t, err)
	for _, tc := range []struct {
		format, fields string
		showsSignature bool
	}{
		{"json", "id", false},
		{"json", "id,meta", true},
		{"toon", "id", false},
		{"toon", "id,meta", true},
		{"gcx", "", true},
		{"compact", "", false},
	} {
		t.Run(tc.format+"/"+tc.fields, func(t *testing.T) {
			first := render(before, tc.format, tc.fields)
			second := render(after, tc.format, tc.fields)
			text, ok := singleTextContent(second)
			require.True(t, ok)
			if tc.format == "compact" {
				require.Equal(t, "function Size demo.go:3\n", text)
			} else {
				require.Contains(t, text, "demo.go::Size")
			}
			if tc.format == "toon" {
				require.True(t, strings.HasPrefix(text, "nodes[1]"), "TOON must not fall back to JSON: %s", text)
			}
			require.Equal(t, tc.showsSignature, strings.Contains(text, "func Size() uint"))
			tag, hit, err := rebuildFileSummaryValidator(first, etag)
			require.NoError(t, err)
			require.Equal(t, tc.format == "json" && tc.fields == "id", hit, "projection and format affect matches only through the reply")
			_, hit, err = rebuildFileSummaryValidator(second, tag)
			require.NoError(t, err)
			require.Equal(t, !tc.showsSignature, hit)
		})
	}
}

func TestRebuildFileSummaryValidatorRidersAndBudgetReceipt(t *testing.T) {
	base := mcp.NewToolResultText(`{"total_nodes":1,"freshness":{"head_id":"first"}}`)
	tag, _, err := rebuildFileSummaryValidator(base, "")
	require.NoError(t, err)
	for name, changed := range map[string]*mcp.CallToolResult{
		"body rider":     mcp.NewToolResultText(`{"total_nodes":1,"freshness":{"head_id":"second"}}`),
		"envelope rider": mergeResultMeta(mcp.NewToolResultText(`{"total_nodes":1,"freshness":{"head_id":"first"}}`), map[string]any{"freshness": map[string]any{"head_id": "envelope"}}),
		"budget receipt": mcp.NewToolResultText(`{"total_nodes":1,"freshness":{"head_id":"first"},"_truncated_by_budget":true}`),
	} {
		t.Run(name, func(t *testing.T) {
			updated, hit, err := rebuildFileSummaryValidator(changed, tag)
			require.NoError(t, err)
			require.NotEqual(t, tag, updated)
			require.False(t, hit)
		})
	}
}

func TestRebuildFileSummaryValidatorDoesNotMatchFailedReply(t *testing.T) {
	for _, result := range []*mcp.CallToolResult{nil, mcp.NewToolResultError("graph read failed")} {
		tag, hit, err := rebuildFileSummaryValidator(result, "")
		require.NoError(t, err)
		require.Empty(t, tag)
		require.False(t, hit)
	}
	tag, hit, err := rebuildFileSummaryValidator(&mcp.CallToolResult{StructuredContent: make(chan int)}, "")
	require.Error(t, err)
	require.Empty(t, tag)
	require.False(t, hit)
}
