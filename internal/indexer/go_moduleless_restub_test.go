package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestGoExternRestoreModulelessBind(t *testing.T) {
	const provider = "package store\nfunc Open() {}\n"
	for _, tc := range []struct {
		name, dir, manifest, module, importPath, parked string
	}{
		{"moduleless", "", "", "", "example.test/outer/store", "unresolved::Open"},
		{"nested_module_only", "", "store/go.mod", "example.test/outer/store", "example.test/outer/store", "unresolved::Open"},
		{"root_module", "", "go.mod", "example.test/app", "example.test/app/store", "external-call::dep::example.test/app/store"},
		{"nested_in_root", "tools/", "tools/go.mod", "example.test/tool", "example.test/tool/store", "external-call::dep::example.test/tool/store"},
		{"nested_two_levels", "tools/inner/", "tools/inner/go.mod", "example.test/inner", "example.test/inner/store", "external-call::dep::example.test/inner/store"},
	} {
		for _, backend := range []string{"memory", "sqlite_reopen"} {
			t.Run(tc.name+"/"+backend, func(t *testing.T) {
				root := t.TempDir()
				callerFile := tc.dir + "use.go"
				providerFile := tc.dir + "store/store.go"
				tree := map[string]string{
					callerFile:   "package app\nimport store \"" + tc.importPath + "\"\nfunc Use() { store.Open() }\n",
					providerFile: provider,
				}
				if tc.manifest != "" {
					tree[tc.manifest] = "module " + tc.module + "\n"
				}
				if tc.manifest == "go.mod" {
					tree["other/other.go"] = "package other\nfunc Open() {}\n"
					tree["decoy/store/store.go"] = provider
				}
				if tc.dir != "" {
					tree["go.mod"] = "module example.test/root\n"
					tree["store/store.go"] = provider
					tree["tools/go.mod"] = "module example.test/tool\n"
				}
				builderWriteTree(t, root, tree)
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
				caller := fnNodeID(t, g, "repo/"+callerFile, "Use")
				target := fnNodeID(t, g, "repo/"+providerFile, "Open")
				initial := callEdgeFrom(t, g, caller)
				require.Equal(t, target, initial.To, "fixture: bind to the same-repo package")
				require.Equal(t, "unresolved::extern::"+tc.importPath+"::Open", initial.Meta["go_extern_target"])
				if tc.manifest == "go.mod" {
					require.NotNil(t, g.GetNode("repo/other/other.go::Open"))
					require.NotNil(t, g.GetNode("repo/decoy/store/store.go::Open"))
				}

				if tc.dir != "" {
					require.NotNil(t, g.GetNode("repo/store/store.go::Open"), "root module has a same-package-name decoy")
				}

				path := filepath.Join(root, providerFile)
				for cycle := range 2 {
					bumpMtime(t, path, "package store\n")
					require.NoError(t, idx.IndexFile(path))
					parked := callEdgeFrom(t, g, caller)
					parkedTo, parkedMarker := parked.To, parked.Meta["go_extern_target"]
					require.NotEqual(t, target, parkedTo, "withdrawal must park the call")
					if db != nil && cycle == 0 {
						idx.Close()
						require.NoError(t, db.Close())
						reopened, err := store_sqlite.Open(dbPath)
						require.NoError(t, err)
						db, g = reopened, reopened
						idx = newIndexer()
						require.Equal(t, parkedTo, callTargetFrom(t, g, caller), "park survives SQLite reopen")
					}
					bumpMtime(t, path, provider)
					require.NoError(t, idx.IndexFile(path))
					require.Equalf(t, target, callTargetFrom(t, g, caller), "restore must rebind from %s", parkedTo)
					require.Equal(t, tc.parked, parkedTo, "the park key depends on the root manifest")
					if tc.manifest == "go.mod" || tc.dir != "" {
						require.Equal(t, "dep::"+tc.importPath+"::Open", parkedMarker)
					}
					bumpMtime(t, path, provider+"\n// Follow-up save.\n")
					require.NoError(t, idx.IndexFile(path))
					require.Equal(t, target, callTargetFrom(t, g, caller))
				}
			})
		}
	}
}
