package indexer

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

func TestR51NativeShadowDrainWriteOccurrence(t *testing.T) {
	for _, mode := range []string{"committed", "collision", "unchecked"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			shadow := graph.New()
			first := &graph.Edge{From: "src", To: "dst", Kind: graph.EdgeCalls, FilePath: "fixture.go", Line: 9,
				Origin: "first", Confidence: 0.25, Meta: map[string]any{"tag": "first"}}
			last := *first
			last.Origin, last.Meta = "last", map[string]any{"tag": "last"}
			sibling := *first
			sibling.Line = 2 // insertion slot 1 sorts before insertion slot 0
			shadow.AddEdge(first)
			shadow.AddEdge(&sibling)
			shadow.AddEdge(&last)
			var target graph.Store = graph.New()
			if mode != "unchecked" {
				s, err := store_sqlite.Open(filepath.Join(root, "graph.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				target = s
				if mode == "collision" { s.AddEdge(first) }
			}
			path := filepath.Join(root, "drain.ndjson")
			h := strings.Repeat("1", 64)
			require.NoError(t, graph.R51Start(path, graph.R51Header{Run: "fixture", Route: "shadow",
				Native: "1a742a090f940dfcd9469f7bebda56352fc5edf3", Corpus: "fixture", Profile: "test", Manifest: h, Observer: h, Selection: h},
				graph.R51Limits{Rows: 100, Bytes: 1 << 20, RowBytes: 16 << 10}))
			t.Cleanup(func() { if graph.R51Capturing() { _ = graph.R51Finish() } })
			var batchID uint64
			for batch, edges := range shadow.R51DrainEdgeBatches(16, 0) {
				require.Zero(t, batchID)
				batchID = batch
				require.Equal(t, []*graph.Edge{&sibling, &last}, edges)
				require.NoError(t, drainAddBatch(graph.R51DrainWriterContext(t.Context(), batch), target, nil, edges))
			}
			require.NotZero(t, batchID)
			require.Empty(t, shadow.GetOutEdges("src"))
			native := target.GetOutEdges("src")
			require.Len(t, native, 2)
			want := "last"
			if mode == "collision" { want = "first" }
			for _, edge := range native {
				if edge.Line == 9 { require.Equal(t, want, edge.Origin); require.Equal(t, want, edge.Meta["tag"]) }
			}
			finish := graph.R51Finish()
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			if mode != "committed" {
				require.Error(t, finish)
				require.NotContains(t, string(data), `"type":"footer"`)
				if mode == "collision" {
					require.ErrorContains(t, finish, "did not materialize a new physical row")
					require.Contains(t, string(data), `"outcome":"ignored"`)
				} else {
					require.ErrorContains(t, finish, "no committed writer occurrence")
					require.Contains(t, string(data), `"op":"unsupported"`)
				}
				return
			}
			require.NoError(t, finish)
			type physical struct {
				ID int64 `json:"id"`
				Generation int64 `json:"view_gen"`
				Value json.RawMessage `json:"value"`
			}
			type row struct {
				Batch uint64 `json:"batch"`
				Window uint64 `json:"window"`
				Offers int `json:"offers"`
				Ordinal int `json:"ordinal"`
				Slot int `json:"slot"`
				Edge json.RawMessage `json:"edge"`
				LogicalOffer json.RawMessage `json:"logical_offer"`
				EncodedOffer json.RawMessage `json:"encoded_offer"`
				Outcome string `json:"outcome"`
				After *physical `json:"after"`
				Before *physical `json:"before"`
			}
			var slots, written []row
			var window uint64
			var batchSeen, committed bool
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var event struct { Producer string `json:"producer"`; Op string `json:"op"`; Data row `json:"data"` }
				require.NoError(t, json.Unmarshal([]byte(line), &event))
				d := event.Data
				switch event.Producer {
				case "shadow.drain":
					require.Equal(t, batchID, d.Batch)
					if event.Op == "batch" { batchSeen = true; require.Equal(t, 2, d.Offers) }
					if event.Op == "row" { require.True(t, batchSeen); slots = append(slots, d) }
				case "sqlite.add-batch":
					require.Equal(t, batchID, d.Batch)
					require.False(t, committed)
					if window == 0 { window = d.Window }
					require.Equal(t, window, d.Window)
					if event.Op == "statement-row" { written = append(written, d) }
					if event.Op == "write-committed" { committed = true; require.Len(t, written, 2) }
				}
			}
			require.True(t, committed)
			require.Len(t, slots, 2)
			require.Len(t, written, 2)
			require.Equal(t, 1, slots[0].Slot)
			require.Equal(t, 0, slots[1].Slot)
			for i := range slots {
				require.Equal(t, i, slots[i].Ordinal)
				require.Equal(t, i, written[i].Ordinal)
				require.Equal(t, slots[i].Edge, written[i].LogicalOffer)
				require.Equal(t, "inserted", written[i].Outcome)
				require.Nil(t, written[i].Before)
				require.NotNil(t, written[i].After)
				require.Positive(t, written[i].After.ID)
				require.Equal(t, target.(*store_sqlite.Store).ViewGeneration(), written[i].After.Generation)
				require.Equal(t, written[i].EncodedOffer, written[i].After.Value)
			}
			require.NotEqual(t, written[0].After.ID, written[1].After.ID)
		})
	}
}
