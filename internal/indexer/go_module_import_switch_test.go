package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestGoExternCallerFallbackResolvesChangedImport(t *testing.T) {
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
				callerFile: callerSource, providerFile: providerSource, "new/new.go": "package newpkg\nfunc Open() {}\n",
			})
			g, mi := indexGoRestubFixture(t, backend, []config.RepoEntry{{Name: "repo", Path: root}})
			full := callEdgeFrom(t, g, caller)
			require.Equal(t, target, full.To)
			require.Equal(t, marker, full.Meta["go_extern_target"])

			idx := mi.GetIndexer("repo")
			path := filepath.Join(root, callerFile)
			bumpMtime(t, path, strings.Replace(callerSource, "example.test/app/store", "example.test/app/new", 1)+"func Extra() {}\n")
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
			assert.Equal(t, "repo/new/new.go::Open", edge.To, "after import edit in fallback")
			assert.Equal(t, "unresolved::extern::example.test/app/new::Open", edge.Meta["go_extern_target"], "the restub marker must name the newly imported package")
			provider := filepath.Join(root, providerFile)
			bumpMtime(t, provider, driverOnly)
			require.NoError(t, idx.IndexFile(provider))
			assert.Equal(t, "repo/new/new.go::Open", callEdgeFrom(t, g, caller).To, "after old package Open is withdrawn")
		})
	}
}

func TestGoExternBatchImportSwitchRebindsBothSites(t *testing.T) {
	const callerFile = "use.go"
	const caller = "repo/use.go::Use"
	const body = "package app\nimport db \"example.test/app/a\"\nfunc Use() {\n\tdb.Open()\n\tdb.Open()\n}\n"
	for _, backend := range []string{"memory", "sqlite_reopen"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			builderWriteTree(t, root, map[string]string{
				"go.mod":   "module example.test/app\n",
				"a/db.go":  "package a\nfunc Open() {}\n",
				"b/db.go":  "package b\nfunc Open() {}\n",
				callerFile: body,
			})
			builderGit(t, root, "init", "-q")

			var g graph.Store = graph.New()
			var db *store_sqlite.Store
			dbPath := filepath.Join(t.TempDir(), "graph.sqlite")
			openDB := func() {
				var err error
				db, err = store_sqlite.Open(dbPath)
				require.NoError(t, err)
				opened := db
				t.Cleanup(func() { require.NoError(t, opened.Close()) })
				g = db
			}
			if backend == "sqlite_reopen" {
				openDB()
			}
			newIndexer := func() *Indexer {
				idx := newTestIndexer(g)
				t.Cleanup(idx.Close)
				idx.SetRootPath(root)
				idx.SetRepoPrefix("repo")
				return idx
			}
			idx := newIndexer()
			_, err := idx.IndexCtx(t.Context(), root)
			require.NoError(t, err)
			require.NotNil(t, g.GetNode("repo/b/db.go::Open"))
			checkCalls := func(pkg string) {
				t.Helper()
				sites := make(map[int]int)
				for _, e := range g.GetOutEdges(caller) {
					if e.Kind != graph.EdgeCalls {
						continue
					}
					sites[e.Line]++
					assert.Equal(t, "repo/"+pkg+"/db.go::Open", e.To, "target at line %d", e.Line)
					assert.Equal(t, "unresolved::extern::example.test/app/"+pkg+"::Open", e.Meta["go_extern_target"], "marker at line %d", e.Line)
				}
				require.Equal(t, map[int]int{4: 1, 5: 1}, sites)
			}
			checkCalls("a")
			if db != nil {
				idx.Close()
				require.NoError(t, db.Close())
				openDB()
				idx = newIndexer()
				checkCalls("a")
			}
			path := filepath.Join(root, callerFile)
			for _, save := range []struct{ pkg, extra string }{
				{"b", "func Extra() {}\n"},
				{"b", "func Followup() {}\n"},
				{"a", ""},
			} {
				bumpMtime(t, path, strings.Replace(body, "example.test/app/a", "example.test/app/"+save.pkg, 1)+save.extra)
				result, err := idx.incrementalWatcherPaths(root, []string{path}, incrementalPathMode{forceExplicitFiles: true})
				require.NoError(t, err)
				require.Empty(t, result.FailedFiles)
				checkCalls(save.pkg)
			}
		})
	}
}
