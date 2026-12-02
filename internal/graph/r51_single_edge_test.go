package graph_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestR51NativeSingleShadowAddEdge(t *testing.T) {
	g := graph.New()
	path := filepath.Join(t.TempDir(), "add-edge.ndjson")
	require.NoError(t, graph.R51Start(path, r51TestHeader("shadow"), graph.R51Limits{Rows: 100, Bytes: 1 << 20, RowBytes: 16 << 10}))
	t.Cleanup(func() { if graph.R51Capturing() { _ = graph.R51Finish() } })
	first := &graph.Edge{From: "src", To: "dst", Kind: graph.EdgeCalls, FilePath: "fixture.go", Line: 7,
		Origin: "first", Confidence: 0.25, Meta: map[string]any{"tag": "first"}}
	replaced := *first
	replaced.Origin, replaced.Confidence, replaced.Meta = "replacement", 0.875, map[string]any{"tag": "replacement"}
	sibling := *first
	sibling.Line = 8
	g.AddEdge(first)
	g.AddEdge(&sibling)
	g.AddEdge(&replaced)
	g.AddEdge(nil)
	g.AddEdge(&graph.Edge{From: "src", To: "target#param:0", Kind: graph.EdgeImplements})
	require.Equal(t, []*graph.Edge{&replaced, &sibling}, g.GetOutEdges("src"))
	require.NoError(t, g.VerifyEdgeIdentities())
	require.NoError(t, graph.R51Finish())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	type row struct {
		Window uint64 `json:"window"`
		Ordinal int `json:"ordinal"`
		Slot int `json:"slot"`
		Outcome string `json:"outcome"`
		Before json.RawMessage `json:"before"`
		After json.RawMessage `json:"after"`
		Affected int `json:"affected"`
		Offered int `json:"offered"`
	}
	var rows, finishes []row
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var event struct {
			Producer string `json:"producer"`
			Op string `json:"op"`
			Data row `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		if event.Producer == "shadow.add-edge" {
			switch event.Op {
			case "row": rows = append(rows, event.Data)
			case "complete": finishes = append(finishes, event.Data)
			}
		}
	}
	require.Len(t, rows, 5)
	require.Len(t, finishes, 5)
	for i := range rows {
		require.NotZero(t, rows[i].Window)
		if i > 0 { require.Greater(t, rows[i].Window, rows[i-1].Window) }
		require.Zero(t, rows[i].Ordinal)
		require.Equal(t, rows[i].Window, finishes[i].Window)
		require.Equal(t, 1, finishes[i].Offered)
		if i < 3 { require.Equal(t, 1, finishes[i].Affected) } else { require.Zero(t, finishes[i].Affected) }
	}
	require.Equal(t, []string{"inserted", "inserted", "replaced", "refused", "refused"}, []string{rows[0].Outcome, rows[1].Outcome, rows[2].Outcome, rows[3].Outcome, rows[4].Outcome})
	require.Equal(t, rows[0].Slot, rows[2].Slot)
	require.NotEqual(t, rows[0].Slot, rows[1].Slot)
	require.JSONEq(t, "null", string(rows[0].Before))
	require.Equal(t, rows[0].After, rows[2].Before)
	require.NotEqual(t, string(rows[2].Before), string(rows[2].After))
	require.Contains(t, string(rows[2].After), `"origin":"replacement"`)
	require.Contains(t, string(rows[2].After), `"confidence_bits":4606056518893174784`)
	for _, r := range rows[3:] {
		require.JSONEq(t, "null", string(r.Before))
		require.JSONEq(t, "null", string(r.After))
	}
}
