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

func TestRebuildJSTSModuleCaptureFingerprintAndReceipt(t *testing.T) {
	for _, tc := range []struct {
		path, source string
		ext          parser.Extractor
	}{
		{"use.ts", `import { F as Alias } from './f';
export function use() { Alias(); [1].slice(0); }
export class Worker { perform() {} static staticMethod() {} get getter() { return () => {}; } set setter(fn: () => void) {} }`, languages.NewTypeScriptExtractor()},
		{"use.js", "import { F as Alias } from './f'; export function use() { Alias(); [1].slice(0); }", languages.NewJavaScriptExtractor()},
		{"use.go", "package p; func use(xs []int) { _ = len(xs) }", languages.NewGoExtractor()},
		{"use.py", "def run():\n    return 1\n", languages.NewPythonExtractor()},
		{"use.vue", "<script setup lang=\"ts\">\nimport {F} from './f'; F();\n</script>", languages.NewVueExtractor()},
	} {
		t.Run(tc.path, func(t *testing.T) {
			old, err := parser.Extract(tc.ext, tc.path, []byte(tc.source), parser.ExtractionOptions{CaptureBuiltinReceiverFacts: true})
			require.NoError(t, err)
			defer old.ReleaseTree()
			var current *parser.ExtractionResult
			if ext, ok := tc.ext.(parser.OptionsExtractor); ok && capturesRebuildBuiltinReceiverFacts(tc.ext.Language()) {
				current, err = parser.Extract(rebuildBuiltinReceiverExtractor{Extractor: tc.ext, capture: ext}, tc.path, []byte(tc.source), parser.ExtractionOptions{})
			} else {
				current, err = parser.Extract(tc.ext, tc.path, []byte(tc.source), parser.ExtractionOptions{})
			}
			require.NoError(t, err)
			defer current.ReleaseTree()
			stampRebuildExtractionGraphFingerprint(old)
			stampRebuildExtractionGraphFingerprint(current)
			require.Equal(t, storedExtractionGraphFingerprints(old.Nodes), storedExtractionGraphFingerprints(current.Nodes))
			encode := func(res *parser.ExtractionResult) []byte {
				wire, err := store_pebble.EncodeParseFacts(store_pebble.ParseFacts{Nodes: res.Nodes, Edges: res.Edges, EffectiveLanguage: tc.ext.Language(), File: graph.FileMetaRow{FilePath: tc.path, NodeCount: len(res.Nodes)}})
				require.NoError(t, err)
				return wire
			}
			before, after := encode(old), encode(current)
			if !capturesRebuildJSTSModuleFacts(tc.ext.Language()) {
				require.Equal(t, before, after, "non-JS/TS receipt bytes")
				return
			}
			require.NotEqual(t, before, after)
			read, err := store_pebble.DecodeParseFacts(after)
			require.NoError(t, err)
			require.Equal(t, current.Nodes, read.Nodes)
			require.Equal(t, current.Edges, read.Edges)
			var module, call bool
			var instanceMethods []string
			for _, n := range current.Nodes {
				if n.Meta[graph.RebuildJSTSInstanceMethodMeta] == true {
					instanceMethods = append(instanceMethods, n.ID)
					delete(n.Meta, graph.RebuildJSTSInstanceMethodMeta)
				}
				if _, ok := n.Meta[graph.RebuildJSTSModuleMeta].([]string); ok {
					module = true
					delete(n.Meta, graph.RebuildJSTSModuleMeta)
					if len(n.Meta) == 0 {
						n.Meta = nil
					}
				}
			}
			for _, e := range current.Edges {
				if _, ok := e.Meta[graph.RebuildJSTSCallMeta].([]string); ok {
					call = true
					delete(e.Meta, graph.RebuildJSTSCallMeta)
					if len(e.Meta) == 0 {
						e.Meta = nil
					}
				}
			}
			require.True(t, module && call)
			if tc.path == "use.ts" {
				require.Equal(t, []string{"use.ts::Worker.perform"}, instanceMethods)
			} else {
				require.Empty(t, instanceMethods)
			}
			require.Equal(t, before, encode(current), "removing capture-only keys restores exact prior raw bytes")
		})
	}
}
