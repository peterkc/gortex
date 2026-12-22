package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// usageFitInputKey is a request-local observer used by the F4 regression test.
// The observer sees the node list that enters Native's JSON fitter.
type usageFitInputKey struct{}

func (s *Server) returnUsageReply(ctx context.Context, req mcp.CallToolRequest, sg *query.SubGraph, getter graph.NodeGetter, scope ResolvedScope, read *rebuildRead) (*mcp.CallToolResult, error) {
	if read == nil {
		ctx = s.withNativeRelationMarker(ctx, req, scope)
	}
	if strings.EqualFold(strings.TrimSpace(req.GetString("group_by", "")), "file") {
		grouped := groupUsagesByFile(sg)
		format := req.GetString("format", "")
		jsonFormat := format == "json" || (format == "" && !s.isTOON(ctx, req) && !s.isGCX(ctx, req))
		if read == nil || len(sg.Edges) == 0 || !jsonFormat {
			if nativeRelationMarkerEnabled(ctx) {
				return s.returnNativeMarkerGroups(ctx, req, grouped, sg, scope)
			}
			return s.respondScopedJSONOrTOON(ctx, req, grouped, scope)
		}
		res, err := finishRebuildUsageGroups(req, read, fitNativeJSON(ctx, req, grouped))
		return withScopeResult(res, err, scope)
	}
	if s.isGCX(ctx, req) && !isCompact(req) {
		res, err := s.gcxResponseWithBudget(req)(encodeFindUsages(sg, getter))
		return withScopeResult(s.markNativeRelationText(ctx, res, sg, nativeRelationGCXNodes, nativeMarkerGCX), err, scope)
	}
	if read == nil {
		sg.Nodes = s.withAbsPaths(ctx, sg.Nodes)
	} else if !read.selectedSearch() {
		// Each node came from this read, so do not copy the F4 list.
		for _, n := range sg.Nodes {
			n.AbsoluteFilePath = read.absoluteFilePath(n)
		}
	}
	format := req.GetString("format", "")
	if !s.isTOON(ctx, req) && !isCompact(req) && format != "mermaid" && format != "dot" {
		payload := newUsageResponse(sg, getter)
		if observe, ok := ctx.Value(usageFitInputKey{}).(func(int)); ok {
			observe(len(payload.Nodes))
		}
		fitted := fitNativeJSON(ctx, req, payload)
		if read != nil {
			return withScopeResult(finishRebuildUsageJSON(req, read, payload, fitted), nil, scope)
		}
		res, err := mcp.NewToolResultJSON(fitted)
		return withScopeResult(s.markNativeRelationJSON(ctx, res, sg), err, scope)
	}
	if read != nil && s.isTOON(ctx, req) && !isCompact(req) && format != "mermaid" && format != "dot" {
		return withScopeResult(returnRebuildGraphTOON(req, read, sg, func(t *query.SubGraph) string {
			return subGraphToTOON(t, getter)
		}), nil, scope)
	}
	res, err := s.returnPreparedSubGraph(ctx, req, sg, getter)
	return withScopeResult(res, err, scope)
}

func finishRebuildUsageGroups(req mcp.CallToolRequest, read *rebuildRead, fitted any) (*mcp.CallToolResult, error) {
	if obj, ok := fitted.(map[string]any); ok {
		// Keep the fitted group values intact: decoding them into maps
		// would reorder the fields of Native's group and usage structs.
		withRider := maps.Clone(obj)
		withRider["freshness"] = read.freshnessFields(read.partial, read.coverage)
		withRider["index"] = map[string]any{"profile": string(read.witness.Profile)}
		body, err := json.Marshal(withRider)
		budget := effectiveBudget(req)
		if err == nil && (budget <= 0 || len(body) <= budget) {
			read.graphReplyRendered = true
			return mcp.NewToolResultText(string(body)), nil
		}
	}
	// Let normal decoration refit the result when the rider does not fit.
	return mcp.NewToolResultJSON(fitted)
}

func finishRebuildUsageJSON(req mcp.CallToolRequest, read *rebuildRead, payload *usageResponse, fitted any) *mcp.CallToolResult {
	rider := read.freshnessFields(read.partial, read.coverage)
	index := map[string]any{"profile": string(read.witness.Profile)}
	var body []byte
	var err error
	obj, _ := fitted.(map[string]any)
	if obj != nil {
		obj["freshness"], obj["index"] = rider, index
		body, err = json.Marshal(obj)
	} else {
		body, err = json.Marshal(struct {
			*usageResponse
			Freshness map[string]any `json:"freshness"`
			Index     map[string]any `json:"index"`
		}{payload, rider, index})
	}
	if err != nil {
		return mcp.NewToolResultError(err.Error())
	}
	read.graphReplyRendered = true
	budget := effectiveBudget(req)
	if budget <= 0 || len(body) <= budget {
		return mcp.NewToolResultText(string(body))
	}
	if obj == nil {
		if err := json.Unmarshal(body, &obj); err != nil {
			return mcp.NewToolResultError(err.Error())
		}
	}
	return fitRebuildCallerRider(obj, budget, rider, index)
}
