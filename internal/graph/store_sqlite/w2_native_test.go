package store_sqlite_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
 "sync"
 "time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/progress"
	"go.uber.org/zap"
)

// Time the existing inline IndexCtx contract phase, not its parse workers.
func TestW2NativeContractPass(t *testing.T) {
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
	defer idx.Close()
	require.Equal(t, 8, cfg.Index.Workers)
	var phase w2ContractProgress
	entry, err := idx.IndexCtx(progress.WithReporter(t.Context(), &phase), root)
	require.NoError(t, err)
	require.NotNil(t, entry)
	phase.mu.Lock()
	starts, ends, ns := phase.starts, phase.ends, phase.duration.Nanoseconds()
	phase.mu.Unlock()
	require.Equal(t, 1, starts, "extracting contracts phase")
	require.Equal(t, 1, ends, "test edge pass phase")
	require.Positive(t, ns)
	require.NotNil(t, idx.ContractRegistry())
	contracts := len(idx.ContractRegistry().All())
	require.Positive(t, contracts)
	counts := map[string]int64{"nodes": int64(g.NodeCount()), "edges": int64(g.EdgeCount()), "files": int64(entry.FileCount), "workers": int64(cfg.Index.Workers), "contract_ns": ns, "contracts": int64(contracts)}
	t.Logf("W2 native contract pass: %v", counts)
	require.NoError(t, g.CheckpointWAL())
	err = g.Close()
	closed = true
	require.NoError(t, err)
	data, err := json.MarshalIndent(counts, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(countPath, append(data, '\n'), 0600))
}

type w2ContractProgress struct {
	mu sync.Mutex
	started time.Time
	duration time.Duration
	starts, ends int
}

func (p *w2ContractProgress) Report(stage string, _, _ int) {
	if stage != "extracting contracts" && stage != "test edge pass" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if stage == "extracting contracts" {
		p.starts++
		p.started = time.Now()
	} else if p.starts == 1 {
		p.ends++
		p.duration = time.Since(p.started)
	}
}
