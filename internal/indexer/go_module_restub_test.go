package indexer

import (
	"context"
	"fmt"
	"os"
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

func TestGoExternWorkspaceRestoresNestedProvider(t *testing.T) {
	const provider = "package store\nfunc Open() {}\n"
	for _, tc := range []struct {
		name, dir, importPath, parked string
	}{
		{"nested", "tools/", "example.test/tool/store", "external-call::dep::example.test/tool/store"},
		{"root", "", "example.test/root/store", "external-call::dep::example.test/root/store"},
		{"moduleless", "", "example.test/root/store", "unresolved::Open"},
	} {
		for _, backend := range []string{"memory", "sqlite_reopen"} {
			t.Run(tc.name+"/"+backend, func(t *testing.T) {
				t.Setenv("GORTEX_MERKLE", "0")
				root, decoy := t.TempDir(), t.TempDir()
				providerFile, callerFile := tc.dir+"store/store.go", tc.dir+"app/use.go"
				files := map[string]string{
					callerFile:   "package app\nimport \"" + tc.importPath + "\"\nfunc Use() { store.Open() }\n",
					providerFile: provider,
				}
				if tc.name != "moduleless" {
					files["go.mod"] = "module example.test/root\n"
				}
				if tc.dir != "" {
					files["tools/go.mod"] = "module example.test/tool\n"
					files["store/store.go"] = provider
				}
				builderWriteTree(t, root, files)
				builderGit(t, root, "init", "-q")
				builderWriteTree(t, decoy, map[string]string{
					"go.mod": "module example.test/decoy\n", "store/store.go": provider,
				})
				builderGit(t, decoy, "init", "-q")
				repos := []config.RepoEntry{{Name: "repo", Path: root, Workspace: "shared"}, {Name: "decoy", Path: decoy, Workspace: "shared"}}
				var g graph.Store = graph.New()
				dbPath := filepath.Join(t.TempDir(), "graph.sqlite")
				open := func() *store_sqlite.Store {
					db, err := store_sqlite.Open(dbPath)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, db.Close()) })
					return db
				}
				var db *store_sqlite.Store
				if backend == "sqlite_reopen" {
					db = open()
					g = db
				}
				newWorkspace := func() *MultiIndexer {
					cm := newTestConfigManager(t)
					cm.Global().Repos = repos
					mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
					t.Cleanup(func() { require.NoError(t, mi.Close(context.WithoutCancel(t.Context()))) })
					return mi
				}
				mi := newWorkspace()
				_, err := mi.IndexAll()
				require.NoError(t, err)
				caller, target := "repo/"+callerFile+"::Use", "repo/"+providerFile+"::Open"
				require.Equal(t, target, callTargetFrom(t, g, caller), "cold bind")
				require.NotNil(t, g.GetNode("decoy/store/store.go::Open"))
				if tc.dir != "" {
					require.NotNil(t, g.GetNode("repo/store/store.go::Open"))
				}
				path := filepath.Join(root, providerFile)
				save := func(contents string) {
					bumpMtime(t, path, contents)
					result, err := mi.IncrementalReindexRepo("repo", []string{path})
					require.NoError(t, err)
					require.Empty(t, result.FailedFiles)
				}
				for cycle := range 2 {
					save("package store\n")
					parked := callEdgeFrom(t, g, caller)
					require.Equal(t, tc.parked, parked.To, "withdrawal must not bind a decoy")
					if tc.name != "moduleless" {
						require.Equal(t, "dep::"+tc.importPath+"::Open", parked.Meta["go_extern_target"])
					}
					if db != nil && cycle == 0 {
						prior := make(map[string]map[string]int64)
						for _, entry := range repos {
							prior[entry.Name] = mi.GetIndexer(entry.Name).FileMtimes()
						}
						require.NoError(t, mi.Close(t.Context()))
						require.NoError(t, db.Close())
						db = open()
						g = db
						mi = newWorkspace()
						for _, entry := range repos {
							_, err := mi.ReconcileRepoCtx(t.Context(), entry, prior[entry.Name])
							require.NoError(t, err)
						}
						require.Equal(t, tc.parked, callTargetFrom(t, g, caller), "parked after reopen")
					}
					if tc.name == "nested" && cycle == 1 {
						// Only the importer loses clean manifest authority.
						work := filepath.Join(root, tc.dir, "app/go.work")
						writeFile(t, work, "go 1.27\nuse ..\n")
						save(provider)
						require.NotNil(t, g.GetNode(target))
						require.Equal(t, tc.parked, callTargetFrom(t, g, caller), "provider proof alone must not bind")
						require.NoError(t, os.Remove(work))
						save("package store\n")
					}
					save(provider)
					require.NotNil(t, g.GetNode(target))
					restored := callEdgeFrom(t, g, caller)
					require.Equal(t, target, restored.To, "provider-only restore through the workspace")
					require.False(t, restored.CrossRepo)
					require.Equal(t, "unresolved::extern::"+tc.importPath+"::Open", restored.Meta["go_extern_target"])
					require.NotContains(t, restored.Meta, "go_import")
				}
			})
		}
	}
}

func TestGoExternSaveOwnershipCollision(t *testing.T) {
	const providerFile = "tools/store/store.go"
	const caller = "repo/tools/app/use.go::Use"
	const target = "repo/" + providerFile + "::Open"
	const decoy = "repo/other/store/store.go::Open"
	const provider = "package store\nfunc Open() {}\n"
	const parked = "external-call::dep::example.test/root/other/store"
	for _, route := range []string{"workspace", "standalone"} {
		for _, backend := range []string{"memory", "sqlite"} {
			t.Run(route+"/"+backend, func(t *testing.T) {
				t.Setenv("GORTEX_MERKLE", "0")
				root := t.TempDir()
				builderWriteTree(t, root, map[string]string{
					"go.mod":               "module example.test/root\n",
					"tools/go.mod":         "module example.test/root/other\n",
					"other/go.mod":         "module example.test/other\n",
					"other/store/store.go": provider,
					"tools/app/use.go":     "package app\nimport \"example.test/root/other/store\"\nfunc Use() { store.Open() }\n",
					providerFile:           provider,
				})
				builderGit(t, root, "init", "-q")
				var g graph.Store = graph.New()
				var db *store_sqlite.Store
				dbPath := filepath.Join(t.TempDir(), "graph.sqlite")
				open := func() {
					s, err := store_sqlite.Open(dbPath)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, s.Close()) })
					db, g = s, s
				}
				if backend == "sqlite" {
					open()
				}
				entry := config.RepoEntry{Name: "repo", Path: root}
				newWorkspace := func() *MultiIndexer {
					cm := newTestConfigManager(t)
					cm.Global().Repos = []config.RepoEntry{entry}
					mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
					t.Cleanup(func() { require.NoError(t, mi.Close(context.WithoutCancel(t.Context()))) })
					return mi
				}
				check := func(want, stage string) *graph.Edge {
					t.Helper()
					require.NotNil(t, g.GetNode(decoy), "indexed decoy at %s", stage)
					var calls []*graph.Edge
					for _, edge := range g.GetOutEdges(caller) {
						if edge.Kind == graph.EdgeCalls {
							calls = append(calls, edge)
						}
					}
					require.Len(t, calls, 1, stage)
					require.Equal(t, want, calls[0].To, stage)
					return calls[0]
				}
				var mi *MultiIndexer
				var saveFile func(string)
				if route == "workspace" {
					mi = newWorkspace()
					result, err := mi.IndexAll()
					require.NoError(t, err)
					require.Empty(t, result["repo"].FailedFiles)
					saveFile = func(path string) {
						result, err := mi.IncrementalReindexRepo("repo", []string{path})
						require.NoError(t, err)
						require.Empty(t, result.FailedFiles)
					}
				} else {
					idx := newTestIndexer(g)
					t.Cleanup(idx.Close)
					idx.SetRepoPrefix("repo")
					result, err := idx.Index(root)
					require.NoError(t, err)
					require.Empty(t, result.FailedFiles)
					saveFile = func(path string) { require.NoError(t, idx.IndexFile(path)) }
				}
				check(target, "cold bind")
				path := filepath.Join(root, providerFile)
				bumpMtime(t, path, "package store\n")
				saveFile(path)
				require.Nil(t, g.GetNode(target))
				check(parked, "withdrawn")
				if mi != nil && db != nil {
					mtimes := mi.GetIndexer("repo").FileMtimes()
					require.NoError(t, mi.Close(t.Context()))
					require.NoError(t, db.Close())
					open()
					mi = newWorkspace()
					_, err := mi.ReconcileRepoCtx(t.Context(), entry, mtimes)
					require.NoError(t, err)
					check(parked, "reopened")
				}
				bumpMtime(t, path, provider)
				saveFile(path)
				require.NotNil(t, g.GetNode(target))
				restored := check(target, "provider-only restore")
				require.False(t, restored.CrossRepo)
				require.Equal(t, "unresolved::extern::example.test/root/other/store::Open", restored.Meta["go_extern_target"])
				require.NotContains(t, restored.Meta, "go_import")

				if mi != nil {
					bumpMtime(t, path, "package store\n")
					saveFile(path)
					check(parked, "withdrawn again")
					writeFile(t, filepath.Join(root, "tools/app/go.work"), "go 1.27\nuse ..\n")
					bumpMtime(t, path, provider)
					saveFile(path)
					require.NotNil(t, g.GetNode(target))
					check(parked, "caller go.work blocks exact bind, not a license to bind the decoy")
				}
			})
		}
	}
}

func TestGoExternSaveKeepsCallParkedWithRootOnlyEvidence(t *testing.T) {
	const providerFile = "tools/store/store.go"
	const decoyFile = "other/store/store.go"
	const alternateFile = "alternate/store/store.go"
	const caller = "repo/tools/app/use.go::Use"
	const target = "repo/" + providerFile + "::Open"
	const provider = "package store\nfunc Open() {}\n"
	const parked = "external-call::dep::example.test/root/other/store"
	for _, backend := range []string{"memory", "sqlite_reopened"} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("GORTEX_MERKLE", "0")
			root := t.TempDir()
			builderWriteTree(t, root, map[string]string{
				"go.mod":           "module example.test/root\n",
				"tools/go.mod":     "module example.test/root/other\n",
				"other/go.mod":     "module example.test/other\n",
				"tools/app/use.go": "package app\nimport \"example.test/root/other/store\"\nfunc Use() { store.Open() }\n",
				providerFile:       provider,
				decoyFile:          provider,
				alternateFile:      provider,
			})
			builderGit(t, root, "init", "-q")
			var g graph.Store = graph.New()
			dbPath := filepath.Join(t.TempDir(), "graph.sqlite")
			open := func() *store_sqlite.Store {
				s, err := store_sqlite.Open(dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				g = s
				return s
			}
			var db *store_sqlite.Store
			if backend == "sqlite_reopened" {
				db = open()
			}
			entry := config.RepoEntry{Name: "repo", Path: root}
			cm := newTestConfigManager(t)
			cm.Global().Repos = []config.RepoEntry{entry}
			newWorkspace := func() *MultiIndexer {
				mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.WithoutCancel(t.Context()))) })
				return mi
			}
			mi := newWorkspace()
			check := func(want, stage string) {
				t.Helper()
				require.NotNil(t, g.GetNode("repo/"+decoyFile+"::Open"), stage)
				require.NotNil(t, g.GetNode("repo/"+alternateFile+"::Open"), stage)
				var targets []string
				for _, edge := range g.GetOutEdges(caller) {
					if edge.Kind == graph.EdgeCalls {
						targets = append(targets, edge.To)
					}
				}
				require.Equal(t, []string{want}, targets, stage)
			}
			result, err := mi.IndexAll()
			require.NoError(t, err)
			require.Empty(t, result["repo"].FailedFiles)
			check(target, "cold bind")

			providerPath := filepath.Join(root, providerFile)
			bumpMtime(t, providerPath, "package store\n")
			withdrawn, err := mi.IncrementalReindexRepo("repo", []string{providerPath})
			require.NoError(t, err)
			require.Empty(t, withdrawn.FailedFiles)
			require.Nil(t, g.GetNode(target))
			check(parked, "withdrawn")
			if db != nil {
				mtimes := mi.GetIndexer("repo").FileMtimes()
				require.NoError(t, mi.Close(t.Context()))
				require.NoError(t, db.Close())
				open()
				mi = newWorkspace()
				_, err = mi.ReconcileRepoCtx(t.Context(), entry, mtimes)
				require.NoError(t, err)
				check(parked, "reopened")
			}

			writeFile(t, filepath.Join(root, "other/go.mod"), "module example.test/other\nreplace example.test/dependency => ../local\n")
			decoyPath := filepath.Join(root, decoyFile)
			alternatePath := filepath.Join(root, alternateFile)
			bumpMtime(t, decoyPath, provider+"// Saved decoy.\n")
			bumpMtime(t, alternatePath, provider+"// Saved root package.\n")
			saved, err := mi.IncrementalReindexRepo("repo", []string{decoyPath, alternatePath})
			require.NoError(t, err)
			require.Empty(t, saved.FailedFiles)
			require.Nil(t, g.GetNode(target))
			check(parked, "saved both remaining Open files")
		})
	}
}
