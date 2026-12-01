package serverstack

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/goanalysis"
)

// Given a semantic manager with the go-types provider registered, when the
// shared server hands it to an indexer, then the indexer records go-types'
// output version for Go before any index runs, and closing the server
// restores the process-wide set it replaced.
func TestUseSemanticManagerRecordsProviderOutputVersions(t *testing.T) {
	prior := []semantic.ProviderOutputVersion{{Provider: "earlier", Languages: []string{"python"}, Version: 2}}
	indexer.SetProviderOutputVersions(prior)
	t.Cleanup(func() { indexer.SetProviderOutputVersions(nil) })
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.RegisterProvider(goanalysis.NewProvider(goanalysis.ModeTypeCheck, false, zap.NewNop()))
	idx := indexer.New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())

	s := &SharedServer{}
	s.useSemanticManager(idx, mgr)
	require.Equal(t, []semantic.ProviderOutputVersion{{Provider: "go-types", Languages: []string{"go"}, Version: goanalysis.OutputVersion}},
		indexer.ProviderOutputVersions())
	require.Same(t, mgr, idx.SemanticManager())

	for _, step := range s.cleanup {
		require.NoError(t, step.close())
	}
	require.Equal(t, prior, indexer.ProviderOutputVersions(), "close restores the set the server replaced")
}
