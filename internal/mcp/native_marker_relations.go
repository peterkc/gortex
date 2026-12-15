package mcp

import (
	"context"
	"encoding/json"
	"io"
	"strings"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/toon-format/toon-go"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// Relation custody is attached only at the corresponding Native handlers,
// not every tool that shares a graph renderer.
type nativeMarkerRelationsKey struct{}

func (s *Server) withNativeRelationMarker(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope) context.Context {
	if s.nativeMarkerOn() && s.nativeMarkerBroad(ctx, req, scope, "") {
		return context.WithValue(ctx, nativeMarkerRelationsKey{}, true)
	}
	return ctx
}

func nativeRelationMarkerEnabled(ctx context.Context) bool {
	on, _ := ctx.Value(nativeMarkerRelationsKey{}).(bool)
	return on
}

// Read only occurrences from the fitted shape. Rejoin stable printed IDs
// with the already captured graph rows, not a new read of the live graph.
func nativeRelationJSONNodes(body []byte, sg *query.SubGraph) []*graph.Node {
	var shape struct {
		Nodes  []struct{ ID string }
		Edges  []struct{ From, To string }
		Groups []struct {
			Uses []struct {
				ID string `json:"symbol_id"`
			}
		}
	}
	if json.Unmarshal(body, &shape) != nil {
		return nil
	}
	byID := indexNodes(sg.Nodes)
	var out []*graph.Node
	add := func(id string) {
		if node := byID[id]; node != nil {
			out = append(out, node)
			delete(byID, id)
		}
	}
	for _, n := range shape.Nodes {
		add(n.ID)
	}
	for _, edge := range shape.Edges {
		add(edge.From)
		add(edge.To)
	}
	for _, group := range shape.Groups {
		for _, use := range group.Uses {
			add(use.ID)
		}
	}
	return out
}

func (s *Server) markNativeRelationJSON(ctx context.Context, res *mcp.CallToolResult, sg *query.SubGraph) *mcp.CallToolResult {
	if !nativeRelationMarkerEnabled(ctx) {
		return res
	}
	return placeNativeMarker(ctx, res, func(ctx context.Context, final *mcp.CallToolResult) *mcp.CallToolResult {
		if len(final.Content) == 0 {
			return final
		}
		text, ok := final.Content[0].(mcp.TextContent)
		if !ok || !s.nativeGraphMarker(ctx, nativeRelationJSONNodes([]byte(text.Text), sg)) {
			return final
		}
		return appendNativeJSONMarker(final)
	})
}

func (s *Server) returnNativeMarkerGroups(ctx context.Context, req mcp.CallToolRequest, grouped map[string]any, sg *query.SubGraph, scope ResolvedScope) (*mcp.CallToolResult, error) {
	fitted := fitNativeJSON(ctx, req, grouped)
	if s.isTOON(ctx, req) || s.isGCX(ctx, req) {
		res, err := returnTOON(fitted)
		if err != nil || res.StructuredContent != nil {
			return withScopeResult(s.markNativeRelationJSON(ctx, res, sg), err, scope)
		}
		return withScopeResult(s.markNativeRelationText(ctx, res, sg, nativeRelationTOONNodes, nativeMarkerLine), nil, scope)
	}
	res, err := mcp.NewToolResultJSON(fitted)
	return withScopeResult(s.markNativeRelationJSON(ctx, res, sg), err, scope)
}

func nativeRelationGCXNodes(body string, sg *query.SubGraph) []*graph.Node {
	decoder := wire.NewDecoder(strings.NewReader(body))
	hdr, err := decoder.Header()
	if err != nil || (hdr.Tool != "get_callers.nodes" && hdr.Tool != "find_usages") {
		return nil
	}
	byID := indexNodes(sg.Nodes)
	var out []*graph.Node
	for err == nil {
		if hdr.Tool == "get_callers.nodes" || hdr.Tool == "get_callers.edges" || hdr.Tool == "get_callers.caller_notes" || hdr.Tool == "find_usages" {
			rows, rowErr := decoder.All()
			if rowErr != nil {
				return nil
			}
			for _, row := range rows {
				for _, id := range []string{row["id"], row["from"], row["to"]} {
					if node := byID[id]; node != nil {
						out = append(out, node)
						delete(byID, id)
					}
				}
			}
		}
		hdr, err = decoder.NextSection()
	}
	if err != io.EOF {
		return nil
	}
	return out
}

func nativeRelationTOONNodes(text string, sg *query.SubGraph) []*graph.Node {
	var decoded map[string]any
	if toon.Unmarshal([]byte(text), &decoded) != nil {
		// The Native renderer can fall back to JSON inside MCP text.
		return nativeRelationJSONNodes([]byte(text), sg)
	}
	body, err := json.Marshal(decoded)
	if err != nil {
		return nil
	}
	return nativeRelationJSONNodes(body, sg)
}

func (s *Server) markNativeRelationText(ctx context.Context, res *mcp.CallToolResult, sg *query.SubGraph, nodes func(string, *query.SubGraph) []*graph.Node, placement func(string) string) *mcp.CallToolResult {
	if !nativeRelationMarkerEnabled(ctx) {
		return res
	}
	return placeNativeMarker(ctx, res, func(ctx context.Context, final *mcp.CallToolResult) *mcp.CallToolResult {
		return nativeMarkerText(final, func(body string) string {
			if s.nativeGraphMarker(ctx, nodes(body, sg)) {
				return placement(body)
			}
			return body
		})
	})
}

func nativeRelationCompactNodes(text string, sg *query.SubGraph) []*graph.Node {
	var out []*graph.Node
	for _, n := range sg.Nodes {
		if shouldSkipGraphNode(n) {
			continue
		}
		var found bool
		text, found = strings.CutPrefix(text, compactSubGraphNodeLine(n))
		if !found {
			break
		}
		out = append(out, n)
	}
	return out
}

func (s *Server) returnNativeMarkerDiagram(ctx context.Context, req mcp.CallToolRequest, sg *query.SubGraph, comment string, render func(*query.SubGraph) string) *mcp.CallToolResult {
	if !nativeRelationMarkerEnabled(ctx) {
		return mcp.NewToolResultText(renderDiagramWithinBudget(ctx, req, sg, render))
	}
	budget := effectiveBudget(req)
	text, fitted := fitSubGraphShape(budget, sg, render)
	overflow := budget > 0 && len(text) > budget
	if overflow {
		text = trimTextToBudget(text, budget)
	}
	nodes := fitted.Nodes
	if overflow {
		// The last-resort line cut can fall inside a multiline Mermaid
		// declaration. Count only declarations fully present in the prefix.
		nodes = nativeRelationDiagramPrefix(text, fitted, req.GetString("format", ""))
	} else {
		byID := indexNodes(sg.Nodes)
		nodes = append([]*graph.Node(nil), nodes...)
		for _, edge := range fitted.Edges {
			nodes = append(nodes, byID[edge.From], byID[edge.To])
		}
	}
	return placeNativeMarker(ctx, mcp.NewToolResultText(text), func(ctx context.Context, final *mcp.CallToolResult) *mcp.CallToolResult {
		return nativeMarkerText(final, func(body string) string {
			printed := nodes
			if body != text {
				printed = nativeRelationDiagramPrefix(body, fitted, req.GetString("format", ""))
			}
			if s.nativeGraphMarker(ctx, printed) {
				return comment + nativeMarkerLine(body)
			}
			return body
		})
	})
}

func nativeRelationDiagramPrefix(text string, sg *query.SubGraph, format string) []*graph.Node {
	mermaid := format == "mermaid"
	var separator string
	if mermaid {
		separator = "graph LR\n"
	} else {
		// The DOT renderer ends its fixed leading options with a blank line.
		if header, _, ok := strings.Cut((&query.SubGraph{}).ToDot(), "\n\n"); ok {
			separator = header + "\n\n"
		}
	}
	text, ok := strings.CutPrefix(text, separator)
	if !ok || separator == "" {
		return nil
	}
	var out []*graph.Node
	for _, n := range sg.Nodes {
		nodeGraph := &query.SubGraph{Nodes: []*graph.Node{n}}
		var row string
		if mermaid {
			declaration := strings.TrimPrefix(nodeGraph.ToMermaid(), separator)
			// Renderer inserts a blank line after nodes and another after edges.
			end := strings.LastIndex(declaration, "\n\n\n")
			if end < 0 {
				break
			}
			row = declaration[:end+1]
		} else {
			row, _, _ = strings.Cut(strings.TrimPrefix(nodeGraph.ToDot(), separator), "\n")
			row += "\n"
		}
		text, ok = strings.CutPrefix(text, row)
		if !ok {
			break
		}
		out = append(out, n)
	}
	return out
}
