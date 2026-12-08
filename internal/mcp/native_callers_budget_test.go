package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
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

func TestNativeGetCallersTightJSONBudget(t *testing.T) {
	srv, _, _ := newNativeCallersBudgetFixture(t)
	// exclude_tests keeps this request on the ordinary Go walk.
	args := map[string]any{"id": nativeCallersSeedID, "format": "json", "exclude_tests": true, "max_bytes": 0}
	call := func() string {
		return callToolFrame(t, srv, t.Context(), "get_callers", args)
	}
	// Actual Native MCP text captured on BASE 7ca138e2 (CI run 48063856536).
	const (
		wantFull  = `{"nodes":[{"id":"s.ts::seed","kind":"function","name":"seed","file_path":"s.ts","start_line":1,"language":"typescript","fetched_at":"0001-01-01T00:00:00Z"},{"id":"c.ts::caller","kind":"function","name":"caller","qual_name":"fixture.XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX","file_path":"c.ts","start_line":3,"language":"typescript","fetched_at":"0001-01-01T00:00:00Z"}],"edges":[{"from":"c.ts::caller","to":"s.ts::seed","kind":"calls","file_path":"c.ts","line":4,"confidence_label":"EXTRACTED","origin":"ast_resolved","tier":"ast"}],"total_nodes":2,"total_edges":1,"truncated":false}`
		wantTight = `{"_max_returned_nodes":0,"_original_count_nodes":2,"_truncated_by_budget":true,"edges":[{"confidence_label":"EXTRACTED","file_path":"c.ts","from":"c.ts::caller","kind":"calls","line":4,"origin":"ast_resolved","tier":"ast","to":"s.ts::seed"}],"nodes":[],"total_edges":1,"total_nodes":2,"truncated":false}`
	)

	fullFrame := call()
	full := rebuildWireText(t, fullFrame, false)
	require.Equal(t, wantFull, full)
	require.Greater(t, len(full), nativeCallersTightCap, "fixture must need a cut")
	args["max_bytes"] = len(full)
	require.Equal(t, fullFrame, call(), "a fitting cap must not change the Native reply")

	args["max_bytes"] = nativeCallersTightCap
	tight := rebuildWireText(t, call(), false)
	require.LessOrEqual(t, len(tight), nativeCallersTightCap)
	// Native cuts both nodes but keeps the call and traversal totals.
	require.Equal(t, wantTight, tight)
}
