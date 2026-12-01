package graph_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func r51TestHeader(route string) graph.R51Header {
	h := strings.Repeat("1", 64)
	return graph.R51Header{Run: "ci-rehearsal", Route: route, Native: "1a742a090f940dfcd9469f7bebda56352fc5edf3", Corpus: "fixture", Profile: "test", Manifest: h, Observer: h, Selection: h}
}

func TestR51NativeLineageWriter(t *testing.T) {
	for _, route := range []string{"shadow", "direct"} {
		t.Run(route, func(t *testing.T) {
			root := t.TempDir()
			var store graph.Store = graph.New()
			if route == "direct" {
				s, err := store_sqlite.Open(filepath.Join(root, "fixture.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				store = s
			}
			old := &graph.Edge{From:"caller", Kind:graph.EdgeCalls, To:"before", FilePath:"src.go", Line:3, Meta:map[string]any{"winning":"no"}}
			stationary := &graph.Edge{From:"caller", Kind:graph.EdgeCalls, To:"after", FilePath:"src.go", Line:3, Meta:map[string]any{"winning":"yes"}}
			store.AddEdge(stationary)
			store.AddEdge(old)
			moved := *old
			moved.To = stationary.To
			journal := filepath.Join(root, "lineage.ndjson")
			require.NoError(t, graph.R51Start(journal, r51TestHeader(route), graph.R51Limits{Rows:100, Bytes:1<<20, RowBytes:16<<10}))
			t.Cleanup(func() { if graph.R51Capturing() { _ = graph.R51Finish() } })
			store.ReindexEdges([]graph.EdgeReindex{{Edge:&moved, OldTo:old.To}})
			require.NoError(t, graph.R51Finish())
			require.Error(t, graph.R51Start(journal, r51TestHeader(route), graph.R51Limits{Rows:100, Bytes:1<<20, RowBytes:16<<10}), "must not overwrite")
			rows := store.GetOutEdges(old.From)
			require.Len(t, rows, 1)
			require.Equal(t, "yes", rows[0].Meta["winning"])
			bytes, err := os.ReadFile(journal)
			require.NoError(t, err)
			ops := make(map[string]int)
			for _, row := range strings.Split(strings.TrimSpace(string(bytes)), "\n") {
				var event struct {
					Type string `json:"type"`
					Op string `json:"op"`
				}
				require.NoError(t, json.Unmarshal([]byte(row), &event))
				ops[event.Type+"/"+event.Op]++
			}
			require.Equal(t, 1, ops["header/"])
			require.Equal(t, 1, ops["footer/"])
			require.Equal(t, 1, ops["event/offer"])
			if route == "direct" {
				require.Equal(t, 2, ops["event/row"])
				require.Equal(t, 1, ops["event/committed"])
			} else {
				require.Equal(t, 1, ops["event/collision"])
				require.Equal(t, 1, ops["event/closed"])
			}
		})
	}
}

func TestR51NativeLineageRefusesPartial(t *testing.T) {
	graph.R51Observe("fixture", "disabled", func() map[string]any { t.Fatal("disabled observer read an input"); return nil })
	journal := filepath.Join(t.TempDir(), "lineage.ndjson")
	require.NoError(t, graph.R51Start(journal, r51TestHeader("shadow"), graph.R51Limits{Rows:1, Bytes:1<<20, RowBytes:16<<10}))
	t.Cleanup(func() { if graph.R51Capturing() { _ = graph.R51Finish() } })
	for range 2 {
		graph.R51Observe("fixture", "test", func() map[string]any { return map[string]any{"typed":graph.R51Meta(map[string]any{"slot":int(0)})} })
	}
	require.ErrorContains(t, graph.R51Finish(), "row count limit")
	bytes, err := os.ReadFile(journal)
	require.NoError(t, err)
	require.NotContains(t, string(bytes), `"type":"footer"`)
}
