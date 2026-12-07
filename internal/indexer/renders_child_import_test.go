package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

func TestRendersChildRelativeImportMissAcrossRoutes(t *testing.T) {
	const app = `import { Child, AbsentChild, ChildProvider } from './real.jsx';
import { MissingProvider } from './missing.jsx';
export function App() { return <Child/>; }
export function AbsentApp() { return <AbsentChild/>; }
export function ProviderApp() { return <ChildProvider/>; }
export function MissingApp() { return <MissingProvider/>; }
export function ConventionApp() { return <FreeProvider/>; }
`
	for _, route := range []string{"memory", "sqlite-shadow", "sqlite-direct"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			appPath := filepath.Join(dir, "app.jsx")
			writeFile(t, appPath, app)
			const real = `export function Child() { return <span/>; }`
			realPath := filepath.Join(dir, "real.jsx")
			writeFile(t, realPath, real)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "providers"), 0o755))
			writeFile(t, filepath.Join(dir, "providers", "decoy.jsx"), `export function Child() { return <span/>; }
export function AbsentChild() { return <span/>; }
export function ChildProvider() { return <span/>; }
export function MissingProvider() { return <span/>; }
export function Free() { return <span/>; }`)
			var g graph.Store = graph.New()
			if route != "memory" {
				if route == "sqlite-direct" {
					t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				} else {
					t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
				}
				g = newFTSStore(t)
			}
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			cfg := config.Default().Index
			cfg.Workers = 2
			cfg.SkipUntrackedAssets = false
			idx := New(g, reg, cfg, zap.NewNop())
			t.Cleanup(idx.Close)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			check := func(stage string) {
				t.Helper()
				for from, want := range map[string]string{
					"App":           "real.jsx::Child",
					"AbsentApp":     "unresolved::AbsentChild",
					"ProviderApp":   "unresolved::ChildProvider",
					"MissingApp":    "unresolved::MissingProvider",
					"ConventionApp": "providers/decoy.jsx::Free",
				} {
					// The incremental path does not run React convention synthesis.
					if stage != "cold" && from == "ConventionApp" {
						want = "unresolved::FreeProvider"
					}
					var targets []string
					for _, e := range g.GetOutEdges("app.jsx::" + from) {
						if e.Kind == graph.EdgeRendersChild {
							targets = append(targets, e.To)
						}
					}
					assert.Equal(t, []string{want}, targets, "%s: %s", stage, from)
				}
			}
			check("cold")
			writeFile(t, appPath, "// change\n"+app)
			require.NoError(t, idx.IndexFile(appPath))
			check("incremental")
			// Retry the re-extracted edges once the caller's imports have settled.
			idx.resolver.ResolveFilesAndIncoming([]string{"app.jsx"})
			check("retry")

			writeFile(t, realPath, "// change\n"+real)
			require.NoError(t, idx.IndexFile(realPath))
			idx.resolver.ResolveFilesAndIncoming([]string{"real.jsx"})
			check("callee edit")
		})
	}
}

func TestRendersChildRetryMissingExport(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite-direct"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "app.jsx"), `import { Child } from './real.jsx';
export function App() { return <Child/>; }`)
			realPath := filepath.Join(dir, "real.jsx")
			writeFile(t, realPath, `export function Other() { return <span/>; }`)
			var g graph.Store = graph.New()
			if backend == "sqlite-direct" {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				g = newFTSStore(t)
			}
			reg := parser.NewRegistry()
			reg.Register(languages.NewJavaScriptExtractor())
			idx := New(g, reg, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			_, err := idx.Index(dir)
			require.NoError(t, err)

			rendered := func() *graph.Edge {
				t.Helper()
				for _, e := range g.GetOutEdges("app.jsx::App") {
					if e.Kind == graph.EdgeRendersChild {
						return e
					}
				}
				t.Fatal("missing renders-child edge")
				return nil
			}
			const miss = "jsx_relative_import_miss"
			edge := rendered()
			require.Equal(t, "unresolved::Child", edge.To)
			require.Equal(t, "./real.jsx::Child", edge.Meta[miss])

			// The caller is unchanged: retry its stored binding, not a fresh import.
			writeFile(t, realPath, `export function Child() { return <span/>; }`)
			require.NoError(t, idx.IndexFile(realPath))
			resolver.New(g).ResolveFile("app.jsx")
			edge = rendered()
			assert.Equal(t, "real.jsx::Child", edge.To)
			assert.NotContains(t, edge.Meta, miss)
		})
	}
}
