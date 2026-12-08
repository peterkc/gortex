package indexer

import (
	"context"
	"errors"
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
			const use = "package p\nfunc Use(x int){ Hook(x) }\nfunc Local(Hook func(int), x int){ Hook(x) }\nfunc Alias(x int){ f := Hook; f(x) }\n"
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
			check := func(stage, want string, boundArg bool) {
				t.Helper()
				for _, tc := range []struct{ owner, call, arg string }{
					{"Use", want, want},
					{"Local", "unresolved::go-local::Hook", "use.go::Local#param:Hook"},
					{"Alias", "unresolved::go-local::f", "use.go::Alias#local:f@+1"},
				} {
					for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeArgOf} {
						if tc.owner == "Use" && kind == graph.EdgeArgOf && !boundArg {
							continue // Provider withdrawal drops bound arg_of until the caller is reparsed.
						}
						from, target := "use.go::"+tc.owner, tc.call
						if kind == graph.EdgeArgOf {
							from += "#param:x"
							target = tc.arg
						}
						var targets []string
						for _, e := range g.GetOutEdges(from) {
							if e.Kind == kind {
								targets = append(targets, e.To)
								require.Equal(t, true, e.Meta[graph.MetaGoBareLookup], stage)
								_, local := e.Meta[graph.MetaGoLocalCallAlias]
								require.Equal(t, tc.owner != "Use", local, stage)
							}
						}
						require.Equal(t, []string{target}, targets, "%s: %s %s", stage, from, kind)
					}
				}
			}
			check("cold", "decl.go::Hook", true)
			// Withdraw only the function; the same-name method stays available.
			writeFile(t, callee, decl)
			require.NoError(t, idx.IndexFile(callee))
			idx.resolver.ResolveFilesAndIncoming([]string{"decl.go"})
			check("callee edit", "unresolved::Hook", false)
			writeFile(t, caller, "// edit\n"+use)
			require.NoError(t, idx.IndexFile(caller))
			check("caller edit", "unresolved::Hook", true)
			writeFile(t, callee, decl+"func Hook(int) {}\n")
			require.NoError(t, idx.IndexFile(callee))
			idx.resolver.ResolveFilesAndIncoming([]string{"decl.go"})
			check("callee restored", "decl.go::Hook", true)
		})
	}
}

// A reparse must discard old bare-call and local-call targets, whether it
// comes from the Go 8 upgrade or a later edit to the caller.
func TestGoBareLookupWarmReuse(t *testing.T) {
	t.Setenv("GORTEX_MERKLE", "0")
	const src = `package p
type T struct{}
func (T) Hook() {}
var Hook func()
func Use() { Hook() }
func Local(cancel func()) { defer cancel() }
func Alias() { cancel := cancel; defer cancel() }
`
	const local = "repo/use.go::Local"
	const alias = "repo/use.go::Alias"
	const localStub = "unresolved::go-local::cancel"
	const prodCancel = "repo/a.go::cancel"
	const testCancel = "repo/b_test.go::cancel"
	const caller, method, stub = "repo/use.go::Use", "repo/use.go::T.Hook", "unresolved::Hook"
	for _, name := range []string{"upgrade", "same_version_edit"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			use := filepath.Join(root, "use.go")
			writeFile(t, use, src)
			// One edited file out of three takes the incremental restart path.
			writeFile(t, filepath.Join(root, "a.go"), "package p\nfunc cancel() {}\n")
			writeFile(t, filepath.Join(root, "b_test.go"), "package p_test\nfunc cancel() {}\n")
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
			localEdge := callEdgeFrom(t, s, local)
			aliasEdge := callEdgeFrom(t, s, alias)
			require.Equal(t, localStub, localEdge.To)
			require.Equal(t, localStub, aliasEdge.To)
			require.Equal(t, graph.KindFunction, s.GetNode(testCancel).Kind)
			if name == "upgrade" {
				state, ok, err := s.GetRepoIndexState("repo")
				require.NoError(t, err)
				require.True(t, ok)
				state.ExtractorVersions = snapshotJSON(t, map[string]int{"go": 8})
				require.NoError(t, s.SetRepoIndexState(state))
				delete(edge.Meta, graph.MetaGoBareLookup)
				for _, e := range []*graph.Edge{localEdge, aliasEdge} {
					delete(e.Meta, graph.MetaGoBareLookup)
					delete(e.Meta, graph.MetaGoLocalCallAlias)
				}
				// Go 8 produced different raw and semantic edge fingerprints.
				file := s.GetNode("repo/use.go")
				for _, key := range []string{sourceRawEdgesFingerprintMeta, sourceSemanticFingerprintMeta, sourceCoreFingerprintMeta, sourceMetadataFingerprintMeta} {
					file.Meta[key] = "go-8"
				}
				s.AddNode(file)
			}
			edge.To = method
			s.ReindexEdge(edge, stub)
			localEdge.To, aliasEdge.To = prodCancel, testCancel
			s.ReindexEdge(localEdge, localStub)
			s.ReindexEdge(aliasEdge, localStub)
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
			require.Equal(t, prodCancel, callEdgeFrom(t, s, local).To)
			require.Equal(t, testCancel, callEdgeFrom(t, s, alias).To)
			result, err := warm.ReconcileRepoCtx(t.Context(), entry, s.LoadFileMtimes("repo"))
			require.NoError(t, err)
			require.False(t, result.FullRetrack)
			require.Positive(t, result.StaleFileCount)
			after := callEdgeFrom(t, s, caller)
			require.Equal(t, true, after.Meta[graph.MetaGoBareLookup])
			require.Equal(t, stub, after.To)
			localAfter, aliasAfter := callEdgeFrom(t, s, local), callEdgeFrom(t, s, alias)
			require.Equal(t, true, localAfter.Meta[graph.MetaGoLocalCallAlias])
			require.Equal(t, localStub, localAfter.To)
			require.Equal(t, true, aliasAfter.Meta[graph.MetaGoLocalCallAlias])
			require.Equal(t, localStub, aliasAfter.To)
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

// A package function can pass the bare lookup check yet belong to a test
// package that the production caller cannot use.
func TestGoLocalCallSingleFileReuse(t *testing.T) {
	const from, target = "use.go::Use", "lib_test.go::cancel"
	g := graph.New()
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "cancel", FilePath: "lib_test.go"})
	reuse := map[reuseKey]*reuseVal{{from: from, kind: graph.EdgeCalls, name: "cancel"}: {to: target}}
	for _, tc := range []struct {
		name, stub string
		meta       map[string]any
		want       string
	}{
		{"local", "unresolved::go-local::cancel", map[string]any{graph.MetaGoBareLookup: true, graph.MetaGoLocalCallAlias: true}, "unresolved::go-local::cancel"},
		{"unstamped", "unresolved::cancel", nil, target},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &graph.Edge{From: from, To: tc.stub, Kind: graph.EdgeCalls, FilePath: "use.go", Meta: tc.meta}
			applyResolvedOutEdges(g, []*graph.Edge{e}, reuse, nil)
			require.Equal(t, tc.want, e.To)
		})
	}
}

type failingKindProjection struct {
	graph.Store
	projected []string
}

func (s *failingKindProjection) GetNodeKindsByIDsContext(_ context.Context, ids []string) (map[string]graph.NodeKindRow, error) {
	s.projected = append(s.projected, ids...)
	return nil, errors.New("kind projection failed")
}

func TestGoBareLookupMixedProjectionFailure(t *testing.T) {
	const from, shared, plain, fresh = "use.go::Use", "lib.go::Shared", "lib.go::Plain", "use.go::Fresh"
	g := &failingKindProjection{Store: graph.New()}
	g.AddNode(&graph.Node{ID: shared, Kind: graph.KindFunction, FilePath: "lib.go"})
	g.AddNode(&graph.Node{ID: plain, Kind: graph.KindFunction, FilePath: "lib.go"})
	newNodes := map[string]*graph.Node{fresh: {ID: fresh, Kind: graph.KindFunction, FilePath: "use.go"}}
	bare := map[string]any{graph.MetaGoBareLookup: true}
	edges := []*graph.Edge{
		{From: from, To: "unresolved::Shared", Kind: graph.EdgeCalls, FilePath: "use.go", Meta: bare},
		{From: from, To: "unresolved::Shared", Kind: graph.EdgeCalls, FilePath: "use.go"},
		{From: from, To: "unresolved::Plain", Kind: graph.EdgeCalls, FilePath: "use.go"},
		{From: from, To: "unresolved::Fresh", Kind: graph.EdgeCalls, FilePath: "use.go", Meta: bare},
	}
	reuse := map[reuseKey]*reuseVal{
		{from: from, kind: graph.EdgeCalls, name: "Shared"}: {to: shared},
		{from: from, kind: graph.EdgeCalls, name: "Plain"}:  {to: plain},
		{from: from, kind: graph.EdgeCalls, name: "Fresh"}:  {to: fresh},
	}
	applyResolvedOutEdges(g, edges, reuse, newNodes)
	require.Equal(t, "unresolved::Shared", edges[0].To, "a stamped store-only bind needs target details")
	require.Equal(t, fresh, edges[3].To, "fresh target details do not depend on the store")
	require.Equal(t, shared, edges[1].To, "an unstamped bind to the same target needs only presence")
	require.Equal(t, plain, edges[2].To)
	require.Equal(t, []string{shared}, g.projected)
}

func TestGoBareLookupBatchFreshKindWins(t *testing.T) {
	const file, from, target, stub = "use.go", "use.go::Use", "use.go::Hook", "unresolved::Hook"
	caller := &graph.Node{ID: from, Name: "Use", Kind: graph.KindFunction, FilePath: file}
	old := &graph.Node{ID: target, Name: "Hook", Kind: graph.KindFunction, FilePath: file}
	g := graph.New()
	g.AddBatch([]*graph.Node{caller, old}, []*graph.Edge{
		{From: from, To: target, Kind: graph.EdgeCalls, FilePath: file, Origin: graph.OriginLSPResolved},
	})
	idx := newTestIndexer(g)
	t.Cleanup(idx.Close)
	fresh := &graph.Node{ID: target, Name: "Hook", Kind: graph.KindVariable, FilePath: file}
	edge := &graph.Edge{From: from, To: stub, Kind: graph.EdgeCalls, FilePath: file, Meta: map[string]any{graph.MetaGoBareLookup: true}}
	stage := &incrementalBatchStage{
		relPath: file, graphPath: file, priorNodes: g.GetFileNodes(file),
		result: &parser.ExtractionResult{Nodes: []*graph.Node{caller, fresh}, Edges: []*graph.Edge{edge}},
	}
	// Inspect reuse before the resolver runs so a later pass cannot repair a stale bind.
	idx.commitIncrementalStages([]*incrementalBatchStage{stage}, &reparsePendingEnrichmentBatch{deferResolverCatchup: true})
	require.Equal(t, stub, edge.To)
}
