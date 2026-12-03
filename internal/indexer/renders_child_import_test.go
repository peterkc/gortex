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
)

func TestRendersChildRelativeImportMissAcrossRoutes(t *testing.T) {
	const app = `import { Child, ChildProvider } from './real.jsx';
import { MissingProvider } from './missing.jsx';
export function App() { return <Child/>; }
export function ProviderApp() { return <ChildProvider/>; }
export function MissingApp() { return <MissingProvider/>; }
export function ConventionApp() { return <FreeProvider/>; }
`
	for _, route := range []string{"memory", "sqlite-shadow", "sqlite-direct"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			appPath := filepath.Join(dir, "app.jsx")
			writeFile(t, appPath, app)
			writeFile(t, filepath.Join(dir, "real.jsx"), `export function Other() { return <span/>; }`)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "providers"), 0o755))
			writeFile(t, filepath.Join(dir, "providers", "decoy.jsx"), `export function Child() { return <span/>; }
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
					"App": "unresolved::Child", "ProviderApp": "unresolved::ChildProvider",
					"MissingApp": "unresolved::MissingProvider", "ConventionApp": "providers/decoy.jsx::Free",
				} {
					// The incremental path does not run React convention synthesis.
					if stage == "incremental" && from == "ConventionApp" {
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
		})
	}
}

func TestRendersChildLocalBindingAcrossRoutes(t *testing.T) {
	const dynamic = `export function Wrapper(Component) { return <Component/>; }`
	const static = `export function Wrapper() { return <Component/>; }`
	for _, route := range []string{"memory", "sqlite-shadow", "sqlite-direct"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			appPath := filepath.Join(dir, "app.jsx")
			writeFile(t, appPath, dynamic)
			writeFile(t, filepath.Join(dir, "component.jsx"), `export function Component() { return <span/>; }`)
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
			check := func(stage, want string) {
				t.Helper()
				var targets []string
				for _, e := range g.GetOutEdges("app.jsx::Wrapper") {
					if e.Kind == graph.EdgeRendersChild {
						targets = append(targets, e.To)
					}
				}
				assert.Equal(t, []string{want}, targets, stage)
			}
			check("cold", "unresolved::Component")
			writeFile(t, appPath, static)
			require.NoError(t, idx.IndexFile(appPath))
			check("removed parameter", "component.jsx::Component")
			writeFile(t, appPath, dynamic)
			require.NoError(t, idx.IndexFile(appPath))
			check("restored parameter", "unresolved::Component")
			for _, tc := range []struct{ source, want string }{
				{static, "component.jsx::Component"},
				{dynamic, "unresolved::Component"},
			} {
				writeFile(t, appPath, tc.source)
				result, err := idx.IncrementalReindexPaths(dir, []string{appPath})
				require.NoError(t, err)
				require.Empty(t, result.FailedFiles)
				check("batch: "+tc.source, tc.want)
			}
		})
	}
}
