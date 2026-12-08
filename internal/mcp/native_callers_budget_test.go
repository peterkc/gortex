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
	const (
		seed      = `{"id":"s.ts::seed","kind":"function","name":"seed","file_path":"s.ts","start_line":1,"language":"typescript"}`
		caller    = `{"id":"c.ts::caller","kind":"function","name":"caller","qual_name":"` + nativeCallersQualName + `","file_path":"c.ts","start_line":3,"language":"typescript"}`
		edge      = `{"from":"c.ts::caller","to":"s.ts::seed","kind":"calls","file_path":"c.ts","line":4,"origin":"ast_resolved","tier":"ast","confidence_label":"EXTRACTED"}`
		totals    = `],"edges":[` + edge + `],"total_nodes":2,"total_edges":1,"truncated":false`
		wantFull  = `{"nodes":[` + seed + `,` + caller + totals + `}`
		wantTight = `{"nodes":[` + seed + totals + `,"_truncated_by_budget":true,"_max_returned_nodes":1,"_original_count_nodes":2}`
	)

	fullFrame := call()
	full := rebuildWireText(t, fullFrame, false)
	require.JSONEq(t, wantFull, full)
	require.Greater(t, len(full), nativeCallersTightCap, "fixture must need a cut")
	args["max_bytes"] = len(full)
	require.Equal(t, fullFrame, call(), "a fitting cap must not change the Native reply")

	args["max_bytes"] = nativeCallersTightCap
	tight := rebuildWireText(t, call(), false)
	require.LessOrEqual(t, len(tight), nativeCallersTightCap)
	// Only the caller node disappears. Its edge still points to the seed,
	// and traversal totals and truncation stay distinct from the budget cut.
	require.JSONEq(t, wantTight, tight)
}
