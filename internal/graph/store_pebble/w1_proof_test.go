package store_pebble_test

import (
 "encoding/json"
 "math"
 "os"
 "path/filepath"
 "runtime"
 "runtime/metrics"
 "testing"
 "time"
 "github.com/stretchr/testify/require"
 "github.com/zzet/gortex/internal/config"
 "github.com/zzet/gortex/internal/graph"
 "github.com/zzet/gortex/internal/graph/store_pebble"
 "github.com/zzet/gortex/internal/graph/store_sqlite"
)

type b1Query struct {
 ID, Tool string
 Arguments map[string]any
 Methods []string
}

func TestB1PinnedCorpusReadProof(t *testing.T) {
	root := os.Getenv("B1_CORPUS_ROOT")
	path := os.Getenv("B1_SQLITE_COPY")
	fixture := os.Getenv("B1_QUERY_TRACE")
	require.True(t, filepath.IsAbs(root) && filepath.IsAbs(path) && filepath.IsAbs(fixture), "bind only verifier-approved absolute input paths in the run directory")
	_, err := config.Load(filepath.Join(root, ".gortex.yaml"))
	require.NoError(t, err)
	raw, err := os.ReadFile(fixture)
	require.NoError(t, err)
	var queries []b1Query
	require.NoError(t, json.Unmarshal(raw, &queries))
	require.Len(t, queries, 6)
	stopSample := startW1Metrics(t)
	defer stopSample()
	a, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Close()) })
	b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "native"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	// Both Pebble arms receive the same search fixture, not a migrated native
	// graph. Do not publish native materialized builtin nodes or copy legacy
	// builtin-source edges as if they carried rebuild source custody. Edges
	// that only target a builtin keep their original bytes.
	builtinIDs := make(map[string]bool)
	var nodeCount, edgeCount, builtinSourceCount int
	for kind := range a.Stats().ByKind {
		for n := range a.NodesByKind(graph.NodeKind(kind)) {
			nodeCount++
			if n.Kind == graph.KindBuiltin {
				builtinIDs[n.ID] = true
				continue
			}
			b.AddNode(n)
		}
	}
	for kind := range a.EdgeKindCounts() {
		for e := range a.EdgesByKind(kind) {
			edgeCount++
			if builtinIDs[e.From] || graph.IsBuiltinStub(e.From) {
				builtinSourceCount++
				continue
			}
			b.AddEdge(e)
		}
	}
	require.Equal(t, a.NodeCount(), nodeCount)
	require.Equal(t, a.EdgeCount(), edgeCount)
	require.Equal(t, 290532, nodeCount)
	require.Equal(t, 1473557, edgeCount)
	require.NotEmpty(t, builtinIDs, "fixture must exercise native builtin projection")
	t.Logf("W1FTSINPUT native_nodes=%d native_edges=%d omitted_builtin_nodes=%d omitted_builtin_source_edges=%d fed_nodes=%d fed_edges=%d",
		nodeCount, edgeCount, len(builtinIDs), builtinSourceCount, nodeCount-len(builtinIDs), edgeCount-builtinSourceCount)
	require.Equal(t, "search", os.Getenv("B1_PROOF_KIND"))
	runB1RawSearch(t, a, b)
}

func runB1RawSearch(t *testing.T, sql *store_sqlite.Store, b *store_pebble.BuildStore) {
	wiring, err := os.ReadFile(os.Getenv("B1_RAW_SYMBOL_QUERIES"))
	require.NoError(t, err)
	var cases []struct {
		ID, Text     string
		Repos, Paths []string
		Limit        int
	}
	require.NoError(t, json.Unmarshal(wiring, &cases))
	require.Len(t, cases, 3)
	ctx := t.Context()
	var count int
	for after := int64(0); ; {
		docs, next, err := sql.SymbolFTSGenerationRows(ctx, 0, "", after, 1024)
		require.NoError(t, err)
		for _, doc := range docs {
			require.NoError(t, b.UpsertSymbolFTS(doc.NodeID, doc.Tokens), "SQLite FTS rowid=%d id=%q", doc.RowID, doc.NodeID)
			count++
		}
		if next == 0 {
			break
		}
		require.Greater(t, next, after)
		after = next
	}
	wantCount, err := sql.SymbolFTSCount()
	require.NoError(t, err)
	require.Equal(t, wantCount, count, "all SQLite FTS rows must feed the native builder")
	require.Equal(t, 130452, count)
	t.Logf("loaded %d SQLite FTS documents", count)
	started := time.Now()
	err = b.Publish(ctx)
	t.Logf("B1PROOF full_publish_ns=%d docs=%d", time.Since(started).Nanoseconds(), count)
	require.NoError(t, err)
	started = time.Now()
	require.NoError(t, b.B1ProofDump(ctx, filepath.Join(os.Getenv("W1_RECEIPTS"), "search.bin")))
	t.Logf("B1PROOF oracle_dump_ns=%d", time.Since(started).Nanoseconds())
	for _, q := range cases {
		t.Run(q.ID, func(t *testing.T) {
			ctx := t.Context()
			s, err := b.OpenSnapshot()
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()
			var a, p []graph.SymbolHit
			if len(q.Paths) == 0 {
				a, err = sql.SearchSymbolsRepoScopedContext(ctx, q.Text, q.Repos, q.Limit)
				require.NoError(t, err)
				p, err = s.SearchSymbolsRepoScopedContext(ctx, q.Text, q.Repos, q.Limit)
			} else {
				a, err = sql.B1ProofPathHits(ctx, q.Text, q.Repos, q.Paths, q.Limit)
				require.NoError(t, err)
				p, err = s.B1ProofPathHits(ctx, q.Text, q.Repos, q.Paths, q.Limit)
			}
			require.NoError(t, err)
			require.NoError(t, s.ReadError())
			require.NotEmpty(t, a)
			require.NotEmpty(t, p)
			t.Logf("W1COUNTS query=%s SQLite=%d Pebble=%d", q.ID, len(a), len(p))
			// Retain both full capped orders with exact score bits. A different
			// capped member is not an approved tie until its uncapped score and
			// membership are proved against both arms. No normalizing or waiver.
			for _, arm := range []struct {
				name string
				hits []graph.SymbolHit
			}{{"SQLite", a}, {"Pebble", p}} {
				for i, h := range arm.hits {
					t.Logf("W1HIT query=%s arm=%s rank=%d id=%q score_bits=%016x", q.ID, arm.name, i, h.NodeID, math.Float64bits(h.Score))
				}
			}
		})
	}
}
// Sample heap during the whole test, outside the isolated write clock.
func startW1Metrics(t *testing.T) func() {
 stop, done := make(chan struct{}), make(chan struct{})
 var peak uint64
 var before runtime.MemStats
 runtime.ReadMemStats(&before)
 go func() {
  defer close(done)
  ticker := time.NewTicker(time.Second)
  defer ticker.Stop()
  for {
   var s runtime.MemStats
   runtime.ReadMemStats(&s)
   peak = max(peak, s.HeapAlloc)
   select {
   case <-stop: return
   case <-ticker.C:
   }
  }
 }()
 return func() {
  close(stop); <-done
  var s runtime.MemStats
  runtime.ReadMemStats(&s)
  t.Logf("W1MEM sampled_peak_heap=%d total_alloc_delta=%d allocs_delta=%d gc_delta=%d gc_pause_total_delta_ns=%d", max(peak,s.HeapAlloc), s.TotalAlloc-before.TotalAlloc, s.Mallocs-before.Mallocs, s.NumGC-before.NumGC, s.PauseTotalNs-before.PauseTotalNs)
  samples := []metrics.Sample{{Name:"/cpu/classes/gc/total:cpu-seconds"},{Name:"/cpu/classes/total:cpu-seconds"},{Name:"/gc/heap/goal:bytes"},{Name:"/gc/heap/live:bytes"},{Name:"/sched/pauses/total/gc:seconds"}}
  metrics.Read(samples)
  for _, sample := range samples {
   switch sample.Value.Kind() {
   case metrics.KindUint64: t.Logf("W1RUNTIME %s=%d",sample.Name,sample.Value.Uint64())
   case metrics.KindFloat64: t.Logf("W1RUNTIME %s=%g",sample.Name,sample.Value.Float64())
   case metrics.KindFloat64Histogram: t.Logf("W1RUNTIME %s buckets=%v counts=%v",sample.Name,sample.Value.Float64Histogram().Buckets,sample.Value.Float64Histogram().Counts)
   default: t.Errorf("missing metric %s",sample.Name)
   }
  }
 }
}
