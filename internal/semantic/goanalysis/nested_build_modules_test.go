package goanalysis

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// Nested modules the main module's build includes load with the main module
// on the full and the partial pass; other nested modules load on neither.

// fileBindingStore keeps binding rows per file, as the SQLite store does: a
// repository replacement clears every file, a file replacement only the
// files it names.
type fileBindingStore struct {
	graph.Store
	mu   sync.Mutex
	rows map[string][]graph.SemanticBindingType
}

func newFileBindingStore(g graph.Store) *fileBindingStore {
	return &fileBindingStore{Store: g, rows: map[string][]graph.SemanticBindingType{}}
}

func (s *fileBindingStore) ReplaceSemanticBindingTypes(_ string, rows []graph.SemanticBindingType) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = map[string][]graph.SemanticBindingType{}
	for _, row := range rows {
		s.rows[row.Site.FilePath] = append(s.rows[row.Site.FilePath], row)
	}
	return nil
}

func (s *fileBindingStore) ReplaceSemanticBindingTypesForFiles(_ string, files []string, rows []graph.SemanticBindingType) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, file := range files {
		delete(s.rows, file)
	}
	for _, row := range rows {
		s.rows[row.Site.FilePath] = append(s.rows[row.Site.FilePath], row)
	}
	return nil
}

func (s *fileBindingStore) DeleteSemanticBindingTypesByFiles(_ string, files []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, file := range files {
		delete(s.rows, file)
	}
	return nil
}

// files returns the files that hold binding rows, sorted.
func (s *fileBindingStore) files() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var files []string
	for file := range s.rows {
		files = append(files, file)
	}
	slices.Sort(files)
	return files
}

// replaced is the nested module of a replace target of path.
func replaced(path string) nestedBuildModule { return nestedBuildModule{prefix: path, path: path} }

// nestedBuildFixture is a module whose build includes the nested module
// third/dep (a local replace target of a required module) and excludes two
// others: unreq (a replace target nothing requires) and loose (no replace).
// use/use.go calls into third/dep.
func nestedBuildFixture(t *testing.T) string {
	t.Helper()
	root := resolvedTempDir(t)
	writeFile(t, root, "go.mod", "module example.com/host\n\ngo 1.21\n\n"+
		"require example.com/dep v0.0.0\n\n"+
		"replace example.com/dep => ./third/dep\n\n"+
		"replace example.com/unreq => ./unreq\n")
	writeFile(t, root, "use/use.go", `package use

import "example.com/dep"

func Use() int {
	b := dep.Make()
	return b.N
}
`)
	writeGoMod(t, filepath.Join(root, "third/dep"), "example.com/dep")
	writeFile(t, root, "third/dep/dep.go", `package dep

type Box struct{ N int }

func Make() Box {
	b := Box{N: 1}
	return b
}
`)
	for _, name := range []string{"unreq", "loose"} {
		writeGoMod(t, filepath.Join(root, name), "example.com/"+name)
		writeFile(t, root, name+"/x.go", "package "+name+"\n\ntype X struct{}\n\nvar V = X{}\n")
	}
	return root
}

func nestedBuildGraph() *graph.Graph {
	g := graph.New()
	add := func(id string, kind graph.NodeKind, name, file string, start, end int) {
		g.AddNode(&graph.Node{ID: id, Kind: kind, Name: name, FilePath: file, StartLine: start, EndLine: end, Language: "go"})
	}
	add("use/use.go", graph.KindFile, "use.go", "use/use.go", 1, 8)
	add("use/use.go::Use", graph.KindFunction, "Use", "use/use.go", 5, 8)
	add("third/dep/dep.go", graph.KindFile, "dep.go", "third/dep/dep.go", 1, 8)
	add("third/dep/dep.go::Box", graph.KindType, "Box", "third/dep/dep.go", 3, 3)
	add("third/dep/dep.go::Make", graph.KindFunction, "Make", "third/dep/dep.go", 5, 8)
	return g
}

// Given a module whose go.mod replaces a required module with the nested
// directory third/dep, when the full pass runs, then it writes binding rows
// for the nested module's file, links the main-to-nested call to the in-repo
// node instead of an external one, and counts one nested module loaded and
// two skipped (an unrequired replace target and a module without a replace)
// without failing the load.
func TestFullPassLoadsReplaceTargetNestedModule(t *testing.T) {
	root := nestedBuildFixture(t)
	g := nestedBuildGraph()
	store := newFileBindingStore(g)
	result, err := newTestProvider(t).EnrichRepoContext(context.Background(), store, "", root, nil)
	require.NoError(t, err)

	require.Equal(t, []string{"third/dep/dep.go", "use/use.go"}, store.files())
	var edges []string
	for _, e := range g.AllEdges() {
		edges = append(edges, e.From+" -"+string(e.Kind)+"-> "+e.To)
	}
	require.Contains(t, edges, "use/use.go::Use -calls-> third/dep/dep.go::Make")
	// Make has an in-repo node, so no external node stands in for it. (A
	// nested object without a node, such as the field N, still falls back to
	// an external node: externals classify by module, not by directory.)
	for _, n := range g.AllNodes() {
		require.NotEqual(t, "ext::go:example.com/dep::Make", n.ID)
	}
	require.NotNil(t, result.Compiler)
	require.Equal(t, 1, result.Compiler.NestedModulesLoaded)
	require.Equal(t, 2, result.Compiler.NestedModulesSkipped)
}

// Given the same module, when a partial pass enriches the nested module's
// file and a full pass follows, then the nested file's rows survive the full
// pass: it loads the nested module too, so its repository-wide replacement
// writes them again.
func TestPartialThenFullKeepsNestedModuleRows(t *testing.T) {
	root := nestedBuildFixture(t)
	store := newFileBindingStore(nestedBuildGraph())
	p := newTestProvider(t)
	_, err := p.EnrichFilesContext(context.Background(), store, "", root, []string{"third/dep/dep.go"})
	require.NoError(t, err)
	partial := slices.Clone(store.rows["third/dep/dep.go"])
	require.NotEmpty(t, partial)

	_, err = p.EnrichRepoContext(context.Background(), store, "", root, nil)
	require.NoError(t, err)
	require.Equal(t, partial, store.rows["third/dep/dep.go"], "the full pass writes the rows the partial pass wrote")
}

// Given a store where a pass before this change linked use.go's call to an
// external node for the replace target (ext::go:example.com/dep::Make), when
// the full pass runs, then that provider edge is removed and the in-repo edge
// takes its place. An edge to the same node from another source stays.
func TestFullPassRemovesFormerExternalEdges(t *testing.T) {
	for _, tc := range []struct {
		source  string
		removed bool
	}{
		{source: "go-types", removed: true},
		{source: "resolver", removed: false},
	} {
		t.Run(tc.source, func(t *testing.T) {
			root := nestedBuildFixture(t)
			g := nestedBuildGraph()
			const stale = "ext::go:example.com/dep::Make"
			g.AddNode(&graph.Node{ID: stale, Kind: graph.KindFunction, Name: "Make", FilePath: externalFilePath("example.com/dep"), Language: "go"})
			g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: stale, Kind: graph.EdgeCalls, FilePath: "use/use.go", Line: 6,
				Confidence: 1.0, Origin: graph.OriginLSPResolved, Meta: map[string]any{"semantic_source": tc.source}})

			result, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
			require.NoError(t, err)
			var calls []string
			for _, e := range g.GetOutEdges("use/use.go::Use") {
				if e.Kind == graph.EdgeCalls {
					calls = append(calls, e.To)
				}
			}
			slices.Sort(calls)
			if tc.removed {
				require.Equal(t, []string{"third/dep/dep.go::Make"}, calls)
				require.Equal(t, 1, result.EdgesRefuted)
				return
			}
			require.Equal(t, []string{stale, "third/dep/dep.go::Make"}, calls)
			require.Zero(t, result.EdgesRefuted)
		})
	}
}

// Given nested modules outside the main build (an unrequired replace target
// and a module without a replace), when the partial pass enriches their
// files, then they get no rows and no query, as the full pass gives them
// none.
func TestNestedModuleOutsideBuildGetsNoRows(t *testing.T) {
	root := nestedBuildFixture(t)
	store := newFileBindingStore(nestedBuildGraph())
	p := newTestProvider(t)
	var patternsSeen []string
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		patternsSeen = append(patternsSeen, patterns...)
		return packages.Load(cfg, patterns...)
	}
	_, err := p.EnrichFilesContext(context.Background(), store, "", root, []string{"unreq/x.go", "loose/x.go"})
	require.NoError(t, err)
	require.Empty(t, store.files())
	require.Empty(t, patternsSeen, "nothing is loaded for files outside the build")

	_, err = p.EnrichRepoContext(context.Background(), store, "", root, nil)
	require.NoError(t, err)
	require.NotContains(t, store.files(), "unreq/x.go")
	require.NotContains(t, store.files(), "loose/x.go")
}

// Given a go.work at the load directory that uses the nested module member,
// when the full pass runs, then the member's file gets rows; with GOWORK=off
// the member is outside the build, gets none and is counted as skipped.
func TestFullPassLoadsGoWorkMember(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/host")
	writeFile(t, root, "host.go", "package host\n\ntype H struct{}\n\nvar V = H{}\n")
	writeFile(t, root, "go.work", "go 1.21\n\nuse (\n\t.\n\t./member\n)\n")
	writeGoMod(t, filepath.Join(root, "member"), "example.com/member")
	writeFile(t, root, "member/m.go", "package member\n\ntype M struct{}\n\nvar V = M{}\n")

	for _, tc := range []struct {
		gowork          string
		files           []string
		loaded, skipped int
	}{
		{gowork: "", files: []string{"host.go", "member/m.go"}, loaded: 1},
		{gowork: "off", files: []string{"host.go"}, skipped: 1},
	} {
		t.Run("GOWORK="+tc.gowork, func(t *testing.T) {
			t.Setenv("GOWORK", tc.gowork)
			store := newFileBindingStore(graph.New())
			result, err := newTestProvider(t).EnrichRepoContext(context.Background(), store, "", root, nil)
			require.NoError(t, err)
			require.Equal(t, tc.files, store.files())
			require.Equal(t, tc.loaded, result.Compiler.NestedModulesLoaded)
			require.Equal(t, tc.skipped, result.Compiler.NestedModulesSkipped)
		})
	}
}

// Given a module's go.mod and go.work, when the nested modules the build
// includes are read, then a replace target counts only when its module is
// required at the replaced version, a go.work member counts unless GOWORK
// disables the workspace, and a go.work replace wins over a member's.
func TestFindNestedBuildModules(t *testing.T) {
	root := resolvedTempDir(t)
	writeFile(t, root, "go.mod", "module example.com/host\n\ngo 1.21\n\n"+
		"require (\n\texample.com/dep v0.0.0\n\texample.com/pinned v1.0.0\n)\n\n"+
		"replace example.com/dep => ./dep\n\n"+
		"replace example.com/pinned v1.1.0 => ./pinned\n\n"+
		"replace example.com/unreq => ./unreq\n\n"+
		"replace example.com/nomod => ./nomod\n")
	for _, name := range []string{"dep", "pinned", "unreq", "member"} {
		writeGoMod(t, filepath.Join(root, name), "example.com/"+name)
	}
	writeGoMod(t, filepath.Join(root, "workdep"), "example.com/dep")
	writeFile(t, root, "nomod/n.go", "package nomod\n")
	join := func(name string) string { return filepath.Join(root, name) }

	require.Equal(t, nestedBuildModules{join("dep"): replaced("example.com/dep")}, findNestedBuildModules(root, nil, []string{}))

	writeFile(t, root, "go.work", "go 1.21\n\nuse (\n\t.\n\t./member\n)\n\nreplace example.com/dep => ./workdep\n")
	require.Equal(t, nestedBuildModules{join("member"): {prefix: "./member", path: "example.com/member"}, join("workdep"): replaced("example.com/dep")},
		findNestedBuildModules(root, nil, []string{}))
	require.Equal(t, nestedBuildModules{join("member"): {prefix: "./member", path: "example.com/member"}, join("workdep"): replaced("example.com/dep")},
		findNestedBuildModules(root, nil, []string{"GOWORK=" + join("go.work")}))
	require.Equal(t, nestedBuildModules{join("dep"): replaced("example.com/dep")},
		findNestedBuildModules(root, nil, []string{"GOWORK=" + join("go.work"), "GOWORK=off"}), "the last GOWORK wins, as the go command sees it")
	require.Equal(t, nestedBuildModules{join("dep"): replaced("example.com/dep")},
		findNestedBuildModules(root, nil, []string{"GOWORK=" + filepath.Join(t.TempDir(), "go.work")}), "another workspace file decides the build")

	// A committed tree's go.mod comes from the overlay.
	overlay := map[string][]byte{filepath.Join(root, "go.mod"): []byte("module example.com/host\n\ngo 1.21\n")}
	require.Empty(t, findNestedBuildModules(root, overlay, []string{"GOWORK=off"}))

	modules := nestedBuildModules{join("member"): {prefix: "./member", path: "example.com/member"}, join("workdep"): replaced("example.com/dep")}
	require.Equal(t, []string{"./member/...", "example.com/dep/..."}, modules.patterns())
	require.Equal(t, "./member/sub", modules.patternFor(root, join("member"), join("member/sub")))
	require.Equal(t, "example.com/dep", modules.patternFor(root, join("workdep"), join("workdep")))
	require.Equal(t, "example.com/dep/a/b", modules.patternFor(root, join("workdep"), join("workdep/a/b")))
}

// Given a module without nested modules, when the full pass runs, then the
// compiler load and the dependency index use exactly "./..." as before and
// no nested module is counted.
func TestFullPassWithoutNestedModulesKeepsPatterns(t *testing.T) {
	root := scopeFixture(t)
	var typed, meta [][]string
	p := newTestProvider(t)
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if cfg.Mode&packages.NeedTypes != 0 {
			typed = append(typed, slices.Clone(patterns))
		} else {
			meta = append(meta, slices.Clone(patterns))
		}
		return packages.Load(cfg, patterns...)
	}
	result, err := p.EnrichRepoContext(context.Background(), graph.New(), "", root, nil)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"./..."}}, typed)
	require.Equal(t, [][]string{{"./..."}}, meta)
	require.Zero(t, result.Compiler.NestedModulesLoaded)
	require.Zero(t, result.Compiler.NestedModulesSkipped)
}

// Given a handle file under a nested module the main build includes, when
// the checkout pass plans its roots, then it asks for the whole-module load
// with the nested-module reason; a file under a nested module outside the
// build stays skipped.
func TestPlanHandleRootsNestedBuildModule(t *testing.T) {
	root := nestedBuildFixture(t)
	scope := semantic.CheckoutCompilerScope{HandleRoots: true}
	plan := planHandleRoots(root, root, "r", map[string]struct{}{"r/use/use.go": {}, "r/third/dep/dep.go": {}}, scope)
	require.True(t, plan.full)
	require.Equal(t, semantic.CompilerScopeReasonNestedModule, plan.reason)

	outside := planHandleRoots(root, root, "r", map[string]struct{}{"r/use/use.go": {}, "r/unreq/x.go": {}, "r/loose/x.go": {}}, scope)
	require.False(t, outside.full, outside.reason)
	require.Equal(t, []string{"./use"}, outside.patterns)

	// The checkout pass then writes the nested file's rows for the handle.
	p := newTestProvider(t)
	result, err := runCheckoutScope(t, p, nestedBuildGraph(), root, scope)
	require.NoError(t, err)
	require.Equal(t, semantic.CompilerScopeFull, result.Compiler.Scope)
	require.Equal(t, semantic.CompilerScopeReasonNestedModule, result.Compiler.ScopeReason)
	require.Contains(t, strings.Join(scopeOutput(t, graph.New(), p), "\n"), "binding third/dep/dep.go:6:b=Box")
}

// Given a nested module inside another nested module, when the nested
// module directories are listed, then the walk stops at the outer one; past
// moduleProbeBudget directories it stops and reports the truncation.
func TestNestedModuleDirsStopsAtModulesAndBudget(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/host")
	writeGoMod(t, filepath.Join(root, "a"), "example.com/a")
	writeGoMod(t, filepath.Join(root, "a/b"), "example.com/b")
	dirs, truncated := nestedModuleDirs(root)
	require.Equal(t, []string{filepath.Join(root, "a")}, dirs)
	require.False(t, truncated)

	for i := range moduleProbeBudget {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "many", strconv.Itoa(i)), 0o755))
	}
	_, truncated = nestedModuleDirs(root)
	require.True(t, truncated)
}
