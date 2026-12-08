package mcp

import (
	"encoding/json"
	"fmt"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

const (
	nativeCallersTightCap = 430
	nativeCallersSeedID   = "s.ts::seed"
	nativeCallersCallerID = "c.ts::caller"
	nativeCallersQualName = "fixture.XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX"
)

// newNativeCallersBudgetFixture also returns the input rows so a separate
// pinned fixture can publish them without sharing the Native graph or reader.
func newNativeCallersBudgetFixture(t *testing.T) (*Server, []*graph.Node, []*graph.Edge) {
	t.Helper()
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	nodes := []*graph.Node{
		{ID: nativeCallersSeedID, Kind: graph.KindFunction, Name: "seed", FilePath: "s.ts", StartLine: 1, Language: "typescript"},
		{ID: nativeCallersCallerID, Kind: graph.KindFunction, Name: "caller", QualName: nativeCallersQualName, FilePath: "c.ts", StartLine: 3, Language: "typescript"},
	}
	edges := []*graph.Edge{
		{From: nativeCallersCallerID, To: nativeCallersSeedID, Kind: graph.EdgeCalls, FilePath: "c.ts", Line: 4, Origin: graph.OriginASTResolved, Confidence: 1},
	}
	g := graph.New()
	for _, node := range nodes {
		row := *node
		g.AddNode(&row)
	}
	for _, edge := range edges {
		row := *edge
		g.AddEdge(&row)
	}
	// No indexer or checkout root: the relative paths are not decorated.
	return NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil), nodes, edges
}

// TestCaptureNativeGetCallersTightJSONBudget records the wire result, not an expectation.
func TestCaptureNativeGetCallersTightJSONBudget(t *testing.T) {
	srv, _, _ := newNativeCallersBudgetFixture(t)
	capture := func(label string, capBytes int) string {
		frame := json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_callers","arguments":{"id":%q,"format":"json","exclude_tests":true,"max_bytes":%d}}}`, nativeCallersSeedID, capBytes))
		reply := srv.MCPServer().HandleMessage(t.Context(), frame)
		wire, err := json.Marshal(reply)
		t.Logf("NATIVE_CAPTURE %s cap=%d frame=%s", label, capBytes, wire)
		if err != nil {
			t.Errorf("marshal %s reply: %v", label, err)
		}
		var envelope struct {
			Result *struct {
				IsError bool `json:"isError"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		err = json.Unmarshal(wire, &envelope)
		if err != nil || envelope.Result == nil || envelope.Result.IsError || len(envelope.Result.Content) != 1 || envelope.Result.Content[0].Type != "text" {
			t.Errorf("unexpected %s native reply (see frame above)", label)
			return ""
		}
		text := envelope.Result.Content[0].Text
		t.Logf("NATIVE_CAPTURE %s bytes=%d json=%s", label, len(text), text)
		if !json.Valid([]byte(text)) {
			t.Errorf("invalid %s Native JSON (see bytes above)", label)
		}
		return text
	}
	full := capture("full", 0)
	capture("fit", len(full))
	capture("tight", nativeCallersTightCap)
}
