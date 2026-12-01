package graph_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestR51NativeDerivedAddRemove(t *testing.T) {
	for _, route := range []string{"shadow", "direct"} {
		t.Run(route, func(t *testing.T) {
			var baseline []*graph.Edge
			for _, capture := range []bool{false, true} {
				root := t.TempDir()
				var store graph.Store = graph.New()
				if route == "direct" {
					s, err := store_sqlite.Open(filepath.Join(root, "graph.sqlite"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, s.Close()) })
					store = s
				}
				path := filepath.Join(root, "writer.ndjson")
				if capture {
					require.NoError(t, graph.R51Start(path, r51TestHeader(route), graph.R51Limits{Rows: 100, Bytes: 1 << 20, RowBytes: 16 << 10}))
					t.Cleanup(func() { if graph.R51Capturing() { _ = graph.R51Finish() } })
				}
				first := &graph.Edge{From: "src", To: "dst", Kind: graph.EdgeCalls, FilePath: "fixture.go", Line: 11,
					Origin: "first", Meta: map[string]any{"tag": "first"}}
				last := *first
				last.Origin, last.Meta = "last", map[string]any{"tag": "last"}
				sibling := *first
				sibling.Line, sibling.Origin = 12, "sibling"
				survivor := *first
				survivor.From, survivor.Origin = "other", "survivor"
				addBatch := graph.R51Window()
				graph.R51AddBatch(store, addBatch, nil, []*graph.Edge{first, &last, &sibling, &survivor})
				got := store.GetOutEdges("src")
				require.Len(t, got, 2)
				want := "last"
				if route == "direct" {
					want = "first"
				}
				for _, row := range got {
					if row.Line == 11 {
						require.Equal(t, want, row.Meta["tag"])
					}
				}
				deleteBatch := graph.R51Window()
				ctx := graph.R51WriterContext(context.Background(), deleteBatch)
				removed, supported, err := graph.EvictEdgesFromSourcesByKinds(ctx, store, []string{"src"}, []graph.EdgeKind{graph.EdgeCalls})
				require.NoError(t, err)
				require.True(t, supported)
				require.Equal(t, 2, removed)
				require.Empty(t, store.GetOutEdges("src"))
				final := store.GetOutEdges("other")
				require.Len(t, final, 1)
				require.Equal(t, "survivor", final[0].Origin)
				if !capture {
					baseline = final
					continue
				}
				require.Equal(t, baseline, final)
				require.NoError(t, graph.R51Finish())
				journal, err := os.ReadFile(path)
				require.NoError(t, err)
				type row struct {
					Origin string `json:"origin"`
					Line int `json:"line"`
				}
				type physical struct {
					ID int64 `json:"id"`
					Value struct {
						Origin string `json:"origin"`
						Key []json.RawMessage `json:"key"`
					} `json:"value"`
				}
				var duplicateOutcomes []string
				deleted := map[int]string{}
				var closedAdd, closedDelete, footer bool
				for _, line := range strings.Split(strings.TrimSpace(string(journal)), "\n") {
					var event struct {
						Type string `json:"type"`
						Op string `json:"op"`
						Data struct {
							Batch uint64 `json:"batch"`
							Ordinal int `json:"ordinal"`
							Outcome string `json:"outcome"`
							Before json.RawMessage `json:"before"`
							After json.RawMessage `json:"after"`
						} `json:"data"`
					}
					require.NoError(t, json.Unmarshal([]byte(line), &event))
					data := event.Data
					footer = footer || event.Type == "footer"
					if event.Op == "complete" || event.Op == "write-committed" {
						closedAdd = closedAdd || data.Batch == addBatch
						closedDelete = closedDelete || data.Batch == deleteBatch
					}
					if data.Batch == addBatch && (event.Op == "row" || event.Op == "statement-row") && data.Ordinal < 2 {
						require.Equal(t, len(duplicateOutcomes), data.Ordinal)
						duplicateOutcomes = append(duplicateOutcomes, data.Outcome)
					}
					if data.Batch == deleteBatch && data.Outcome == "deleted" {
						require.JSONEq(t, "null", string(data.After))
						if route == "shadow" {
							var old row
							require.NoError(t, json.Unmarshal(data.Before, &old))
							deleted[old.Line] = old.Origin
						} else {
							var old physical
							require.NoError(t, json.Unmarshal(data.Before, &old))
							require.Positive(t, old.ID)
							require.Len(t, old.Value.Key, 5)
							var callLine int
							require.NoError(t, json.Unmarshal(old.Value.Key[4], &callLine))
							deleted[callLine] = old.Value.Origin
						}
					}
				}
				if route == "shadow" {
					require.Equal(t, []string{"inserted", "replaced"}, duplicateOutcomes)
				} else {
					require.Equal(t, []string{"inserted", "ignored"}, duplicateOutcomes)
				}
				require.Equal(t, map[int]string{11: want, 12: "sibling"}, deleted)
				require.True(t, closedAdd && closedDelete && footer)
			}
		})
	}
}
