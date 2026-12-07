package indexer

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

func TestGoExternCallerFallbackKeepsPackageTarget(t *testing.T) {
	const callerFile = "use.go"
	const callerSource = "package app\nimport db \"example.test/app/store\"\nfunc Use() { db.Open() }\n"
	const providerFile = "store/driver.go"
	const driverOnly = "package store\ntype driver struct{}\nfunc (driver) Open() {}\n"
	const providerSource = driverOnly + "func Open() {}\n"
	const caller = "repo/use.go::Use"
	const target = "repo/store/driver.go::Open"
	const marker = "unresolved::extern::example.test/app/store::Open"

	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("GORTEX_MERKLE", "0")
			root := t.TempDir()
			builderWriteTree(t, root, map[string]string{
				"go.mod": "module example.test/app\n", "other.go": "package app\n",
				callerFile: callerSource, providerFile: providerSource,
			})
			g, mi := indexGoRestubFixture(t, backend, []config.RepoEntry{{Name: "repo", Path: root}})
			full := callEdgeFrom(t, g, caller)
			require.Equal(t, target, full.To)
			require.Equal(t, marker, full.Meta["go_extern_target"])

			idx := mi.GetIndexer("repo")
			path := filepath.Join(root, callerFile)
			bumpMtime(t, path, callerSource+"func Extra() {}\n")
			ext, ok := idx.registry.GetByLanguage("go")
			require.True(t, ok)
			mover := &savingExtractor{Extractor: ext, trigger: callerFile, path: path, line: "func Later() {}\n"}
			mover.armed.Store(true)
			idx.registry.Register(mover)
			core, logs := observer.New(zap.InfoLevel)
			idx.logger = zap.New(core)
			_, err := mi.IncrementalReindexRepo("repo", []string{path})
			require.NoError(t, err)
			require.False(t, mover.armed.Load(), "the save must invalidate the prepared parse")
			fallbacks := 0
			for _, entry := range logs.FilterMessage("indexer: reconcile phase complete").All() {
				if entry.ContextMap()["phase"] == "chunk_fallback_parse_apply" {
					fallbacks++
				}
			}
			require.Equal(t, 1, fallbacks, "the caller edit must fall back to indexFile")

			edge := callEdgeFrom(t, g, caller)
			assert.Equal(t, target, edge.To)
			assert.Equal(t, marker, edge.Meta["go_extern_target"], "after caller fallback")

			provider := filepath.Join(root, providerFile)
			bumpMtime(t, provider, driverOnly)
			require.NoError(t, idx.IndexFile(provider))
			assert.Equal(t, "external-call::dep::example.test/app/store", callEdgeFrom(t, g, caller).To, "after package Open is withdrawn")
			bumpMtime(t, provider, providerSource)
			require.NoError(t, idx.IndexFile(provider))
			assert.Equal(t, target, callEdgeFrom(t, g, caller).To, "after package Open returns")
		})
	}
}

func TestGoExternProviderContractEditRepointsDataflow(t *testing.T) {
	const v1 = "package store\nfunc Open() string { return \"\" }\n"
	const v2 = "package store\nfunc Open(n ...int) string { return \"\" }\n"
	const use = `package app
import db "example.test/app/store"
func Use() string {
	sink(db.Open())
	return db.Open()
}
func sink(s string) string { return s }
`
	for _, route := range []string{"local", "cross_repo"} {
		for _, backend := range []string{"memory", "sqlite"} {
			t.Run(route+"/"+backend, func(t *testing.T) {
				t.Setenv("GORTEX_MERKLE", "0")
				fixture := func(src string) (graph.Store, *MultiIndexer, string, string) {
					root := t.TempDir()
					tree := map[string]string{
						"go.mod": "module example.test/app\n\nrequire example.test/app/store v1.0.0\n",
						"use.go": use, "other.go": "package app\n",
					}
					repos := []config.RepoEntry{{Name: "repo", Path: root, Workspace: "shared"}}
					provider, rel := repos[0], "store/store.go"
					if route == "cross_repo" {
						provider, rel = config.RepoEntry{Name: "dep", Path: t.TempDir(), Workspace: "shared"}, "store.go"
						builderWriteTree(t, provider.Path, map[string]string{
							"go.mod": "module example.test/app/store\n", rel: src,
						})
						repos = append(repos, provider)
					} else {
						tree[rel] = src
					}
					builderWriteTree(t, root, tree)
					g, mi := indexGoRestubFixture(t, backend, repos)
					return g, mi, provider.Name, filepath.Join(provider.Path, rel)
				}
				g, mi, provider, path := fixture(v1)
				target := "repo/store/store.go::Open"
				marker, markerValue := "go_extern_target", "unresolved::extern::example.test/app/store::Open"
				if route == "cross_repo" {
					target = "dep/store.go::Open"
					marker, markerValue = "go_import", "example.test/app/store::Open"
				}
				var openCalls []*graph.Edge
				for _, e := range g.GetOutEdges("repo/use.go::Use") {
					if e.Kind == graph.EdgeCalls && e.To == target {
						openCalls = append(openCalls, e)
					}
				}
				require.Len(t, openCalls, 2)
				for _, e := range openCalls {
					require.Equal(t, markerValue, e.Meta[marker])
					require.Equal(t, route == "cross_repo", e.CrossRepo)
				}

				bumpMtime(t, path, v2)
				require.NoError(t, mi.GetIndexer(provider).IndexFile(path))
				fresh, _, _, _ := fixture(v2)
				rows := func(store graph.Store) []string {
					var result []string
					for e := range graph.EdgesLightSeq(store, graph.EdgeArgOf, graph.EdgeValueFlow, graph.EdgeCalls) {
						if e != nil && e.FilePath == "repo/use.go" {
							result = append(result, fmt.Sprintf("%s %s -> %s @%d", e.Kind, e.From, e.To, e.Line))
						}
					}
					return result
				}
				want := rows(fresh)
				require.Contains(t, want, "arg_of "+target+" -> repo/use.go::sink#param:s @4")
				require.Contains(t, want, "value_flow "+target+" -> repo/use.go::Use @5")
				assert.ElementsMatch(t, want, rows(g), "incremental provider edit must match a fresh index")
			})
		}
	}
}

func indexGoRestubFixture(t *testing.T, backend string, repos []config.RepoEntry) (graph.Store, *MultiIndexer) {
	t.Helper()
	var g graph.Store = graph.New()
	if backend == "sqlite" {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		g = s
	}
	cm := newTestConfigManager(t)
	cm.Global().Repos = repos
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.WithoutCancel(t.Context()))) })
	_, err := mi.IndexAll()
	require.NoError(t, err)
	return g, mi
}
