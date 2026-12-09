package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestGoExternRestoreTestProjection(t *testing.T) {
	const testFile = "use_test.go"
	const providerFile = "store/store.go"
	const provider = "package store\nfunc Open() {}\n"
	const withdrawn = "package store\n"
	for _, backend := range []string{"memory", "sqlite_reopen"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			builderWriteTree(t, root, map[string]string{
				"go.mod":     "module example.test/app\n",
				testFile:     "package app_test\nimport (\"testing\"; \"example.test/app/store\")\nfunc TestOpen(t *testing.T) { store.Open() }\n",
				providerFile: provider,
			})
			builderGit(t, root, "init", "-q")
			var g graph.Store = graph.New()
			var db *store_sqlite.Store
			dbPath := filepath.Join(t.TempDir(), "graph.sqlite")
			if backend == "sqlite_reopen" {
				var err error
				db, err = store_sqlite.Open(dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				g = db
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
			caller := fnNodeID(t, g, "repo/"+testFile, "TestOpen")
			target := fnNodeID(t, g, "repo/"+providerFile, "Open")
			require.Equal(t, target, callTargetFrom(t, g, caller))
			markTestSymbolsAndEmitEdges(g)
			require.NotNil(t, findEdge(g, graph.EdgeTests, caller, target), "initial test projection")
			idx.resolver.TakeRetargetedTestCallFiles()

			path := filepath.Join(root, providerFile)
			for cycle := range 2 {
				bumpMtime(t, path, withdrawn)
				require.NoError(t, idx.IndexFile(path))
				require.NotEqual(t, target, callTargetFrom(t, g, caller), "withdrawal must park the call")
				require.Nil(t, findEdge(g, graph.EdgeTests, caller, target), "withdrawal clears the old projection")
				if db != nil && cycle == 0 {
					idx.Close()
					require.NoError(t, db.Close())
					reopened, err := store_sqlite.Open(dbPath)
					require.NoError(t, err)
					db, g = reopened, reopened
					idx = newIndexer()
				}
				bumpMtime(t, path, provider)
				require.NoError(t, idx.IndexFile(path))
				require.Equal(t, target, callTargetFrom(t, g, caller), "restore must first rebind the call")
				require.NotNil(t, findEdge(g, graph.EdgeTests, caller, target), "restored call must regain its projection")

				bumpMtime(t, path, provider+"\n// Follow-up save.\n")
				require.NoError(t, idx.IndexFile(path))
				require.Equal(t, target, callTargetFrom(t, g, caller))
				require.NotNil(t, findEdge(g, graph.EdgeTests, caller, target), "follow-up save keeps the projection")
			}
		})
	}
}
