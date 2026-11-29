package store_sqlite_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"go.uber.org/zap"
)

// Product SQLite and native corpus configuration, using the in-process
// product entrypoints from P2's TestRebuildSQLiteScorecard cold arm.
func TestB1RebuildD26SQLite(t *testing.T) {
	root, dbPath, countPath := os.Getenv("B1_CORPUS"), os.Getenv("B1_SQLITE"), os.Getenv("B1_COUNTS")
	require.True(t, filepath.IsAbs(root) && filepath.IsAbs(dbPath) && filepath.IsAbs(countPath))
	cfg, err := config.Load(filepath.Join(root, ".gortex.yaml"))
	require.NoError(t, err)
	g, err := store_sqlite.Open(dbPath)
	require.NoError(t, err)
	closed := false
	defer func() {
		if !closed {
			require.NoError(t, g.Close())
		}
	}()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	idx.SetRootPath(root)
	entry, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.NotNil(t, entry)
	eng := query.NewEngine(g)
	eng.SetSearchProvider(idx.Search)
	require.NotEmpty(t, eng.SearchSymbols("main", 10), "P2 cold readiness witness")
	counts := map[string]int{"nodes": g.NodeCount(), "edges": g.EdgeCount(), "files": entry.FileCount, "index_result_node_count": entry.NodeCount, "index_result_edge_count": entry.EdgeCount}
	t.Logf("D26 counts: %v", counts)
	require.NoError(t, g.CheckpointWAL())
	err = g.Close()
	closed = true
	require.NoError(t, err)
	data, err := json.MarshalIndent(counts, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(countPath, append(data, '\n'), 0600))
}
