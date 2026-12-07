package indexer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func TestGoBareLookupRestubAcrossRoutes(t *testing.T) {
	for _, route := range []string{"memory", "sqlite-shadow", "sqlite-direct"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			caller, callee := filepath.Join(dir, "use.go"), filepath.Join(dir, "decl.go")
			const use = "package p\nfunc Use(x int){ Hook(x) }\n"
			const decl = "package p\ntype T struct{}\nfunc (T) Hook(int) {}\n"
			writeFile(t, caller, use)
			writeFile(t, callee, decl+"func Hook(int) {}\n")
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
			reg.Register(languages.NewGoExtractor())
			idx := New(g, reg, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			check := func(stage, want string, kinds ...graph.EdgeKind) {
				t.Helper()
				for _, kind := range kinds {
					from := "use.go::Use"
					if kind == graph.EdgeArgOf {
						from += "#param:x"
					}
					var targets []string
					for _, e := range g.GetOutEdges(from) {
						if e.Kind == kind {
							targets = append(targets, e.To)
							require.Equal(t, true, e.Meta[graph.MetaGoBareLookup], stage)
						}
					}
					require.Equal(t, []string{want}, targets, "%s: %s", stage, kind)
				}
			}
			check("cold", "decl.go::Hook", graph.EdgeCalls, graph.EdgeArgOf)
			// Withdraw only the function; the same-name method stays available.
			writeFile(t, callee, decl)
			require.NoError(t, idx.IndexFile(callee))
			idx.resolver.ResolveFilesAndIncoming([]string{"decl.go"})
			// Provider withdrawal drops arg_of until the caller is reparsed.
			check("callee edit", "unresolved::Hook", graph.EdgeCalls)
			writeFile(t, caller, "// edit\n"+use)
			require.NoError(t, idx.IndexFile(caller))
			check("caller edit", "unresolved::Hook", graph.EdgeCalls, graph.EdgeArgOf)
			writeFile(t, callee, decl+"func Hook(int) {}\n")
			require.NoError(t, idx.IndexFile(callee))
			idx.resolver.ResolveFilesAndIncoming([]string{"decl.go"})
			check("callee restored", "decl.go::Hook", graph.EdgeCalls, graph.EdgeArgOf)
		})
	}
}

// A persisted method bind must not survive a reparse of a bare call, whether
// the reparse comes from the Go 8 upgrade or a later edit to the caller.
func TestGoBareLookupWarmReuse(t *testing.T) {
	t.Setenv("GORTEX_MERKLE", "0")
	const src = "package p\ntype T struct{}\nfunc (T) Hook() {}\nvar Hook func()\nfunc Use() { Hook() }\n"
	const caller, method, stub = "repo/use.go::Use", "repo/use.go::T.Hook", "unresolved::Hook"
	for _, name := range []string{"upgrade", "same_version_edit"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			use := filepath.Join(root, "use.go")
			writeFile(t, use, src)
			// One edited file out of three takes the incremental restart path.
			writeFile(t, filepath.Join(root, "a.go"), "package p\n")
			writeFile(t, filepath.Join(root, "b.go"), "package p\n")
			entry := config.RepoEntry{Name: "repo", Path: root}
			cm := newTestConfigManager(t)
			cm.Global().Repos = []config.RepoEntry{entry}
			db := filepath.Join(t.TempDir(), "store.sqlite")
			open := func() (*store_sqlite.Store, *MultiIndexer) {
				t.Helper()
				s, err := store_sqlite.Open(db)
				require.NoError(t, err)
				return s, NewMultiIndexer(s, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
			}
			s, cold := open()
			_, err := cold.IndexAll()
			require.NoError(t, err)
			edge := callEdgeFrom(t, s, caller)
			require.Equal(t, stub, edge.To)
			require.Equal(t, graph.KindMethod, s.GetNode(method).Kind)
			if name == "upgrade" {
				state, ok, err := s.GetRepoIndexState("repo")
				require.NoError(t, err)
				require.True(t, ok)
				state.ExtractorVersions = snapshotJSON(t, map[string]int{"go": 8})
				require.NoError(t, s.SetRepoIndexState(state))
				delete(edge.Meta, graph.MetaGoBareLookup)
				// Go 8 produced different raw and semantic edge fingerprints.
				file := s.GetNode("repo/use.go")
				for _, key := range []string{sourceRawEdgesFingerprintMeta, sourceSemanticFingerprintMeta, sourceCoreFingerprintMeta, sourceMetadataFingerprintMeta} {
					file.Meta[key] = "go-8"
				}
				s.AddNode(file)
			}
			edge.To = method
			s.ReindexEdge(edge, stub)
			require.NoError(t, cold.Close(t.Context()))
			require.NoError(t, s.Close())
			if name == "same_version_edit" {
				writeFile(t, use, src+"func Extra() {}\n")
				later := time.Now().Add(time.Hour)
				require.NoError(t, os.Chtimes(use, later, later))
			}
			s, warm := open()
			defer s.Close()
			defer warm.Close(t.Context())
			stored := callEdgeFrom(t, s, caller)
			require.Equal(t, method, stored.To)
			require.Equal(t, name != "upgrade", stored.Meta[graph.MetaGoBareLookup] == true)
			result, err := warm.ReconcileRepoCtx(t.Context(), entry, s.LoadFileMtimes("repo"))
			require.NoError(t, err)
			require.False(t, result.FullRetrack)
			require.Positive(t, result.StaleFileCount)
			after := callEdgeFrom(t, s, caller)
			require.Equal(t, true, after.Meta[graph.MetaGoBareLookup])
			require.Equal(t, stub, after.To)
		})
	}
}

// At the single-file reuse boundary, a surviving ID alone cannot authorize
// a bare bind. Valid same-directory functions still keep their previous tier.
func TestGoBareLookupSingleFileReuse(t *testing.T) {
	const from, stub = "repo/use.go::Use", "unresolved::Hook"
	for _, tc := range []struct {
		name      string
		kind      graph.NodeKind
		file      string
		bare      bool
		wantReuse int
	}{
		{"same_directory_method", graph.KindMethod, "repo/use.go", true, 0},
		{"other_directory_function", graph.KindFunction, "repo/other/lib.go", true, 0},
		{"same_directory_function", graph.KindFunction, "repo/lib.go", true, 1},
		{"readded_function", graph.KindFunction, "repo/use.go", true, 1},
		{"unstamped_method", graph.KindMethod, "repo/other/lib.go", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &graph.Node{ID: tc.file + "::Hook", Kind: tc.kind, Name: "Hook", FilePath: tc.file}
			g := graph.New()
			var fresh map[string]*graph.Node
			if tc.name == "readded_function" {
				fresh = map[string]*graph.Node{target.ID: target}
			} else {
				g.AddNode(target)
			}
			edge := &graph.Edge{From: from, To: stub, Kind: graph.EdgeCalls, FilePath: "repo/use.go", Meta: map[string]any{graph.MetaGoBareLookup: tc.bare}}
			reuse := map[reuseKey]*reuseVal{{from: from, kind: graph.EdgeCalls, name: "Hook"}: {to: target.ID, origin: graph.OriginLSPResolved}}
			require.Equal(t, tc.wantReuse, applyResolvedOutEdges(g, []*graph.Edge{edge}, reuse, fresh))
			if tc.wantReuse == 0 {
				require.Equal(t, stub, edge.To)
			} else {
				require.Equal(t, target.ID, edge.To)
				require.Equal(t, graph.OriginLSPResolved, edge.Origin)
			}
		})
	}
}
