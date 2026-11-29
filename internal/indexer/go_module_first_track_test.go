package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// Given a Go repository whose caller imports example.org/mono/lib, with lib/
// and a same-suffix decoy aaa/lib that both declare Hello, when the repository
// is tracked for the first time and is not yet a configured root, then the call
// binds to lib/lib.go::Hello, on memory and SQLite, both for a package inside
// the main module and for a nested module that the main module replaces.
func TestGoFirstTrackBindsOwnModulePackage(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, layout := range []string{"package", "nested_module"} {
			t.Run(backend+"/"+layout, func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				dir := t.TempDir()
				gomod := "module example.org/mono\n"
				if layout == "nested_module" {
					gomod += "replace example.org/mono/lib => ./lib\n"
				}
				writeFile(t, filepath.Join(dir, "go.mod"), gomod)
				writeFile(t, filepath.Join(dir, "main.go"), "package caller\nimport pkg \"example.org/mono/lib\"\nfunc Caller() { pkg.Hello() }\n")
				for _, target := range []string{"lib", "aaa/lib"} {
					require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.FromSlash(target)), 0o755))
					writeFile(t, filepath.Join(dir, filepath.FromSlash(target), "lib.go"), "package pkg\nfunc Hello() {}\n")
				}
				if layout == "nested_module" {
					writeFile(t, filepath.Join(dir, "lib", "go.mod"), "module example.org/mono/lib\n")
				}
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, s.Close()) })
					g = s
				}
				mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

				_, err := mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: dir, Name: "a", Workspace: "shared"})
				require.NoError(t, err)

				var calls []*graph.Edge
				for _, e := range g.GetOutEdges("a/main.go::Caller") {
					if e.Kind == graph.EdgeCalls {
						calls = append(calls, e)
					}
				}
				require.Len(t, calls, 1)
				require.Equal(t, "a/lib/lib.go::Hello", calls[0].To)
			})
		}
	}
}
