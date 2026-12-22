package mcp

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/respbudget"
)

// rebuildCallerLinkStatus projects checked node-free calls at render time.
// The scan already rejected invalid status or an unrecognized platform target.
func rebuildCallerLinkStatus(e *graph.Edge) string {
	if graph.IsBuiltinStub(e.To) {
		status, _ := e.LinkStatus()
		return string(status)
	}
	return ""
}

type rebuildCallerEdgeJSON struct {
	*graph.Edge
	LinkStatus string `json:"link_status,omitempty"`
}

type rebuildCallerJSON struct {
	*query.SubGraph
	Edges     []rebuildCallerEdgeJSON `json:"edges"`
	Freshness map[string]any          `json:"freshness,omitempty"`
	Index     map[string]any          `json:"index,omitempty"`
}

// Only a reply containing a platform call needs projected edge rows. Build
// from the selected edges, never from the (potentially much larger) scan.
func rebuildCallerJSONPayload(sg *query.SubGraph) any {
	for _, e := range sg.Edges {
		if rebuildCallerLinkStatus(e) == "" {
			continue
		}
		rows := make([]rebuildCallerEdgeJSON, len(sg.Edges))
		for i, e := range sg.Edges {
			rows[i] = rebuildCallerEdgeJSON{e, rebuildCallerLinkStatus(e)}
		}
		return &rebuildCallerJSON{SubGraph: sg, Edges: rows}
	}
	return sg
}

func (s *Server) returnRebuildCallers(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead, scope ResolvedScope, sg *query.SubGraph) (*mcp.CallToolResult, error) {
	if isCompact(req) || s.isGCX(ctx, req) || s.isTOON(ctx, req) || req.GetString("format", "") == "mermaid" || req.GetString("format", "") == "dot" {
		return s.returnScopedSubGraph(ctx, req, sg, scope)
	}
	if sg.Edges == nil {
		opts := queryOptionsForResolvedScope(scope)
		opts.ExcludeTests = req.GetBool("exclude_tests", false)
		// Scope filtering and the Native hop-set walk initialize their
		// edge lists. Use the base engine's predicate without walking it.
		if resolvedScopeHasFilter(scope) || s.engine.CallerUsesHopSet(opts) {
			sg.Edges = []*graph.Edge{}
		}
	}
	// These rows already belong to this read; do not make another node slice.
	if !read.selectedSearch() {
		for _, n := range sg.Nodes {
			n.AbsoluteFilePath = read.absoluteFilePath(n)
		}
	}
	payload := fitNativeJSON(ctx, req, rebuildCallerJSONPayload(sg))
	rider := read.freshnessFields(read.partial, read.coverage)
	index := map[string]any{"profile": string(read.witness.Profile)}
	var body []byte
	var err error
	var obj map[string]any
	switch p := payload.(type) {
	case map[string]any:
		obj = p
		obj["freshness"], obj["index"] = rider, index
		body, err = json.Marshal(obj)
	case *rebuildCallerJSON:
		p.Freshness, p.Index = rider, index
		body, err = json.Marshal(p)
	default:
		// In the uncapped case the original SubGraph is the encoder input,
		// with the rider added once. Do not decode and re-encode the reply.
		body, err = json.Marshal(struct {
			*query.SubGraph
			Freshness map[string]any `json:"freshness"`
			Index     map[string]any `json:"index"`
		}{sg, rider, index})
	}
	if err != nil {
		return nil, err
	}
	read.graphReplyRendered = true
	budget := effectiveBudget(req)
	if budget <= 0 || len(body) <= budget {
		return decorateResultWithScope(mcp.NewToolResultText(string(body)), scope), nil
	}
	if obj == nil {
		if err := json.Unmarshal(body, &obj); err != nil {
			return nil, err
		}
	}
	res := fitRebuildCallerRider(obj, budget, rider, index)
	return decorateResultWithScope(res, scope), nil
}

// This is a second cut only when the required pin rider didn't fit. Don't
// create a new missing endpoint. The Native first cut can already have one
// (gtx-ra8r); a Native cut that fits with the rider is returned unchanged.
func fitRebuildCallerRider(obj map[string]any, budget int, rider, index map[string]any) *mcp.CallToolResult {
	nodes, _ := obj["nodes"].([]any)
	edges, _ := obj["edges"].([]any)
	originalNodes, originalEdges := len(nodes), len(edges)
	if n, ok := rebuildCallerCount(obj["_original_count_nodes"]); ok {
		originalNodes = n
	}
	if n, ok := rebuildCallerCount(obj["_original_count_edges"]); ok {
		originalEdges = n
	}
	if originalNodes < len(nodes) || originalEdges < len(edges) {
		return rebuildBudgetFallback(nil, budget, rider, index)
	}
	obj[budgetTruncatedKey] = true
	obj["_original_count_nodes"], obj["_original_count_edges"] = originalNodes, originalEdges
	obj["_max_returned_nodes"], obj["_max_returned_edges"] = len(nodes), len(edges)
	respbudget.TrimObject(obj, budget)
	keptNodes, _ := obj["nodes"].([]any)
	keptEdges, _ := obj["edges"].([]any)
	ids := make(map[string]bool, len(keptNodes))
	for _, row := range keptNodes {
		if n, _ := row.(map[string]any); n != nil {
			if id, _ := n["id"].(string); id != "" {
				ids[id] = true
			}
		}
	}
	keptEdges = slices.DeleteFunc(keptEdges, func(row any) bool {
		e, _ := row.(map[string]any)
		from, _ := e["from"].(string)
		to, _ := e["to"].(string)
		return from != "" && !ids[from] || to != "" && !ids[to] && !graph.IsBuiltinStub(to)
	})
	if edges != nil {
		obj["edges"] = keptEdges
	}
	obj["_original_count_nodes"], obj["_original_count_edges"] = originalNodes, originalEdges
	obj["_max_returned_nodes"], obj["_max_returned_edges"] = len(keptNodes), len(keptEdges)
	if body, err := json.Marshal(obj); err == nil && len(body) <= budget {
		return mcp.NewToolResultText(string(body))
	}
	return rebuildBudgetFallback(nil, budget, rider, index)
}

func rebuildCallerCount(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func returnRebuildGraphTOON(req mcp.CallToolRequest, read *rebuildRead, sg *query.SubGraph, render func(*query.SubGraph) string) *mcp.CallToolResult {
	prefix := read.textPrefix(req, true, read.partial, read.coverage)
	budget := effectiveBudget(req)
	text := renderSubGraphWithinBudget(req, sg, render)
	read.graphReplyRendered = true
	if budget <= 0 || len(prefix)+len(text) <= budget {
		return mcp.NewToolResultText(prefix + text)
	}
	if available := budget - len(prefix); available > 0 {
		text = fitSubGraphRender(available, sg, render)
		if len(text) <= available {
			return mcp.NewToolResultText(prefix + text)
		}
	}
	return rebuildBudgetFallback(nil, budget, read.freshnessFields(read.partial, read.coverage), map[string]any{"profile": string(read.witness.Profile)})
}
