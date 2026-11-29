// W3 C5 observer in the disposable pinned native indexer test package.
package indexer

import (
	"database/sql"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// Called with the recorder lock already held, while the producer still owns
// the detached rows. Export every proposal in its original election order.
func (r *w3NativeRecorder) w3C5RawRows(nodes []*graph.Node, edges []*graph.Edge) {
	r.write("c5-native-raw", [3]any{"batch", "ordered", [2]int{len(nodes), len(edges)}})
	for _, n := range nodes {
		r.write("c5-native-raw", [3]any{"N", n.ID, []any{n, w3C5Meta(n.Meta)}})
	}
	for _, e := range edges {
		r.write("c5-native-raw", [3]any{"E", w3NativeEdgeKey(e), []any{w3NativeEdgeValue(e), w3C5Meta(e.Meta)}})
	}
}

func (r *w3NativeRecorder) w3C5Rank(t *testing.T, g *store_sqlite.Store, query string, hits []graph.SymbolHit) {
	t.Helper()
	prefixes, ok := search.FTSRankTerms(query)
	require.True(t, ok)
	stats, counts, err := g.SymbolFTSScoringSnapshot(t.Context(), prefixes)
	require.NoError(t, err)
	r.write("c5-rank", [3]any{"hits", query, w3C5HitBits(hits)})
	r.write("c5-rank", [3]any{"prefix-counts", query, counts})
	r.write("c5-rank", [3]any{"totals", query, [2]int64{stats.Rows, stats.Tokens}})
}

func w3C5HitBits(hits []graph.SymbolHit) [][2]any {
	out := make([][2]any, len(hits))
	for i, hit := range hits {
		out[i] = [2]any{hit.NodeID, math.Float64bits(hit.Score)}
	}
	return out
}

func (r *w3NativeRecorder) w3C5StatusEdge(t *testing.T, g *store_sqlite.Store, db *sql.DB, name string, meta map[string]any, rejected bool) {
	t.Helper()
	e := &graph.Edge{From: "status.go::owner", Kind: graph.EdgeProvides,
		To: "status.go::" + name + "::contract", FilePath: "status.go", Line: 1, Meta: meta}
	key := w3NativeEdgeKey(e)
	r.write("c5-edge-status-control", [3]any{"before-write", key, w3C5Meta(meta)})
	require.NoError(t, g.AddBatchChecked(nil, []*graph.Edge{e}))
	var blob []byte
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT meta FROM edges
		WHERE from_id=? AND kind=? AND to_id=? AND file_path=? AND line=? AND view_gen=0`,
		e.From, e.Kind, e.To, e.FilePath, e.Line).Scan(&blob))
	r.write("c5-edge-status-control", [3]any{"sqlite-meta-blob", key, blob})
	got, err := store_sqlite.W3C5DecodeMeta(blob)
	if rejected {
		require.Error(t, err)
		r.write("c5-edge-status-control", [3]any{"sqlite-read-error", key, err.Error()})
		return
	}
	require.NoError(t, err)
	r.write("c5-edge-status-control", [3]any{"sqlite-decoded", key, w3C5Meta(got)})
	if name == "integer_nested" {
		require.Equal(t, map[string]any{"keeper": "top", "contract_meta": map[string]any{
			"keeper": "nested", "status_codes": []string{},
		}}, got)
		return
	}
	require.Equal(t, meta, got)
}

// Preserve Go type, nil versus empty, and ordered values at the producer.
func w3C5Meta(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = w3C5Meta(item)
		}
		return []any{fmt.Sprintf("%T", v), x == nil, out}
	case []map[string]any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = w3C5Meta(item)
		}
		return []any{fmt.Sprintf("%T", v), x == nil, out}
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = w3C5Meta(item)
		}
		return []any{fmt.Sprintf("%T", v), x == nil, out}
	default:
		return []any{fmt.Sprintf("%T", v), v}
	}
}
