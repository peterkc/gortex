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

func TestW3BPlusWriterWindows(t *testing.T) {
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
			h := r51TestHeader(route)
			h.SitesSHA = strings.Repeat("1", 64)
			h.Sites = map[graph.R51Site]bool{{File: "fixture.php", Line: 3}: true}
			journal := filepath.Join(root, "writers.ndjson")
			require.NoError(t, graph.R51Start(journal, h, graph.R51Limits{Rows: 200, Bytes: 1 << 20, RowBytes: 16 << 10}))
			t.Cleanup(func() {
				if graph.R51Capturing() {
					_ = graph.R51Finish()
				}
			})
			graph.R51Observe("clone-detection", "not-a-writer", func() map[string]any { t.Fatal("evaluated outside-floor producer"); return nil })
			e := &graph.Edge{From: "caller", Kind: graph.EdgeCalls, To: "before", FilePath: "fixture.php", Line: 3, Meta: map[string]any{"witness": "original"}}
			other := *e
			other.FilePath = "outside-file.php"
			other.To = "outside-target"
			store.AddBatch(nil, []*graph.Edge{&other})
			store.AddBatch(nil, []*graph.Edge{e})
			moved := *e
			moved.To = "after"
			moved.Meta = map[string]any{"witness": "successor"}
			store.ReindexEdges([]graph.EdgeReindex{{Edge: &moved, OldTo: "before"}})
			require.NoError(t, graph.R51Finish())
			data, err := os.ReadFile(journal)
			require.NoError(t, err)
			require.NotContains(t, string(data), "outside-target")
			for _, value := range []string{"w3-bplus-native-writers/v1", "original", "successor", `"type":"footer"`} {
				require.Contains(t, string(data), value)
			}
			seen := map[string]int{}
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var ev struct{ Producer, Op string }
				require.NoError(t, json.Unmarshal([]byte(line), &ev))
				seen[ev.Producer+"/"+ev.Op]++
			}
			if route == "shadow" {
				require.Equal(t, 1, seen["shadow.add-batch/row"])
				require.Equal(t, 1, seen["graph.reindex/offer"])
				require.Equal(t, 1, seen["graph.reindex/applied"])
			} else {
				require.Equal(t, 1, seen["sqlite.add-batch/statement-row"])
				require.Equal(t, 1, seen["sqlite.reindex/offer"])
				require.Equal(t, 1, seen["sqlite.reindex-write/write-committed"])
			}
		})
	}
}

func TestW3BPlusWriterRefusesUntrackedSuccessor(t *testing.T) {
	h := r51TestHeader("shadow")
	h.SitesSHA = strings.Repeat("a", 64)
	h.Sites = map[graph.R51Site]bool{{File: "a.php", Line: 2}: true}
	path := filepath.Join(t.TempDir(), "writers.ndjson")
	require.NoError(t, graph.R51Start(path, h, graph.R51Limits{Rows: 32, Bytes: 1 << 20, RowBytes: 16 << 10}))
	t.Cleanup(func() {
		if graph.R51Capturing() {
			_ = graph.R51Finish()
		}
	})
	g := graph.New()
	raw := &graph.Edge{From: "caller", Kind: graph.EdgeCalls, To: "before", FilePath: "a.php", Line: 2}
	g.AddEdge(raw)
	moved := *raw
	moved.To = "after"
	moved.Line = 7
	g.ReindexEdges([]graph.EdgeReindex{{Edge: &moved, OldTo: "before", OldFilePath: "a.php", OldLine: 2, RefreshIdentity: true}})
	require.ErrorContains(t, graph.R51Finish(), "crosses site boundary")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), `"type":"footer"`)
}
