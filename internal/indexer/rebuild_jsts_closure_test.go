package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

// This test has no dependency on the new capture or resolver API. Run it on
// the old source first: main refuses the caller rather than offering a move.
func TestRebuildJSTSImportClosureDirect(t *testing.T) {
	ctx := t.Context()
	build, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "working"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, build.Close()) })
	ext := languages.NewTypeScriptExtractor()
	adapter := rebuildBuiltinReceiverExtractor{Extractor: ext, capture: ext}
	for _, file := range []struct{ path, source string }{
		{"app/use.ts", "import { Run } from '../lib/run.js';\nexport function use() { return Run(); }\n"},
		{"app/decoy.ts", "export function Run() { return 0; }\n"},
		{"lib/run.ts", "export function Run() { return 1; }\n"},
	} {
		result, err := parser.Extract(adapter, file.path, []byte(file.source), parser.ExtractionOptions{})
		require.NoError(t, err)
		require.NotNil(t, result)
		build.AddBatch(result.Nodes, result.Edges)
		result.ReleaseTree()
	}
	opts := rebuildTestLinkOptions(t)
	opts.ScratchParent = t.TempDir()
	require.NoError(t, resolver.RunRebuildMain(ctx, build, opts, resolver.RebuildMainInputs{
		SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) { return page, nil },
	}))
	var calls []*graph.Edge
	require.NoError(t, build.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
		if e.Kind == graph.EdgeCalls && e.FilePath == "app/use.ts" {
			calls = append(calls, e)
		}
		return nil
	}))
	require.Len(t, calls, 1)
	require.Equal(t, "lib/run.ts::Run", calls[0].To)
	require.Equal(t, "app/use.ts::use", calls[0].From)
	require.Equal(t, 2, calls[0].Line)
	require.Equal(t, graph.OriginASTResolved, calls[0].Origin)
	require.Equal(t, 0.9, calls[0].Confidence)
	require.Equal(t, "import_closure", calls[0].Meta["resolution"])
}
