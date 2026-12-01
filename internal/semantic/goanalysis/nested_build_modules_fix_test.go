package goanalysis

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/semantic"
)

// Review round 2 of the nested build modules change: checkout parity, the
// exact removal of former external edges, and the manifest cases the build
// list reader follows.

// outEdges renders from's out-edges of kind as "to@line", sorted.
func outEdges(g graph.Store, from string, kind graph.EdgeKind) []string {
	var edges []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == kind {
			edges = append(edges, e.To)
		}
	}
	slices.Sort(edges)
	return edges
}

// useHandleGraph is the handle of a checkout pass that changed use/use.go
// only.
func useHandleGraph() *graph.Graph {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "use/use.go", Kind: graph.KindFile, Name: "use.go", FilePath: "use/use.go", StartLine: 1, EndLine: 8, Language: "go"})
	g.AddNode(&graph.Node{ID: "use/use.go::Use", Kind: graph.KindFunction, Name: "Use", FilePath: "use/use.go", StartLine: 5, EndLine: 8, Language: "go"})
	return g
}

// depLayerReader serves third/dep/dep.go's nodes as the layer below a
// checkout handle.
func depLayerReader() *recordingDeclarationReader {
	var nodes []*graph.Node
	for _, n := range nestedBuildGraph().AllNodes() {
		if n.FilePath == "third/dep/dep.go" {
			nodes = append(nodes, n)
		}
	}
	return &recordingDeclarationReader{nodes: map[string][]*graph.Node{"third/dep/dep.go": nodes}}
}

// Given a handle that carries only use/use.go, whose call goes into the
// replace target third/dep, when the checkout pass loads the handle's roots
// (third/dep loads as a dependency) and maps declarations through the layer
// below, then it writes the in-repo edge the full pass writes, not an edge to
// the external node; with -trimpath positions too.
func TestCheckoutPassMapsNestedModuleDeclarations(t *testing.T) {
	root := nestedBuildFixture(t)
	const want = "third/dep/dep.go::Make"
	full := nestedBuildGraph()
	_, err := newTestProvider(t).EnrichRepoContext(context.Background(), full, "", root, nil)
	require.NoError(t, err)
	require.Contains(t, outEdges(full, "use/use.go::Use", graph.EdgeCalls), want)

	for _, tc := range []struct {
		name  string
		scope semantic.CheckoutCompilerScope
		trim  bool
	}{
		{name: "handle_roots", scope: semantic.CheckoutCompilerScope{HandleRoots: true}},
		{name: "trimmed_cache", scope: cachedScope, trim: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestProvider(t)
			if tc.trim {
				p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
					trimmed := *cfg
					trimmed.BuildFlags = append(slices.Clone(cfg.BuildFlags), "-trimpath")
					return packages.Load(&trimmed, patterns...)
				}
			}
			scope := tc.scope
			scope.Declarations = depLayerReader()
			handle := useHandleGraph()
			result, err := runCheckoutScope(t, p, handle, root, scope)
			require.NoError(t, err)
			require.Equal(t, semantic.CompilerScopeHandleRoots, result.Compiler.Scope)
			require.Equal(t, []string{want}, outEdges(handle, "use/use.go::Use", graph.EdgeCalls))
		})
	}
}

// Given a store holding two of this provider's former edges from Use to the
// external node of Make (lines 6 and 7) and another source's edge on the
// same caller, target and kind (line 8), when the full pass runs over a Use
// that calls Make twice, then both provider edges are removed, each once,
// and the other source's edge stays, on both backends.
func TestFullPassRemovesOnlyItsOwnFormerEdge(t *testing.T) {
	for _, backend := range []struct {
		name string
		open func(*testing.T) graph.Store
	}{
		{name: "memory", open: func(*testing.T) graph.Store { return graph.New() }},
		{name: "sqlite", open: func(t *testing.T) graph.Store {
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			return store
		}},
	} {
		t.Run(backend.name, func(t *testing.T) {
			root := nestedBuildFixture(t)
			writeFile(t, root, "use/use.go", `package use

import "example.com/dep"

func Use() int {
	b, c := dep.Make(), dep.Make()
	return b.N + c.N
}
`)
			g := backend.open(t)
			for _, n := range nestedBuildGraph().AllNodes() {
				g.AddNode(n)
			}
			const stale = "ext::go:example.com/dep::Make"
			g.AddNode(&graph.Node{ID: stale, Kind: graph.KindFunction, Name: "Make", FilePath: externalFilePath("example.com/dep"), Language: "go"})
			g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: stale, Kind: graph.EdgeCalls, FilePath: "use/use.go", Line: 6,
				Confidence: 1.0, Origin: graph.OriginLSPResolved, Meta: map[string]any{"semantic_source": "go-types"}})
			g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: stale, Kind: graph.EdgeCalls, FilePath: "use/use.go", Line: 7,
				Confidence: 1.0, Origin: graph.OriginLSPResolved, Meta: map[string]any{"semantic_source": "go-types"}})
			g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: stale, Kind: graph.EdgeCalls, FilePath: "use/use.go", Line: 8,
				Confidence: 0.5, Origin: graph.OriginTextMatched, Meta: map[string]any{"semantic_source": "resolver"}})

			result, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
			require.NoError(t, err)
			require.Equal(t, 2, result.EdgesRefuted)
			var lines []int
			for _, e := range g.GetOutEdges("use/use.go::Use") {
				if e.To == stale {
					lines = append(lines, e.Line)
				}
			}
			require.Equal(t, []int{8}, lines, "the other source's edge stays")
			require.Contains(t, outEdges(g, "use/use.go::Use", graph.EdgeCalls), "third/dep/dep.go::Make")
		})
	}
}

// Given a replace target whose package variable N has a node and whose
// field Box.N has none, and a store holding this provider's edge from Use to
// ext::...::N, the node an older pass gave both, when the full pass runs,
// then that edge is refuted: the var's use lands on its node, and the
// field's use, an in-repo object without a node, gets no edge, as in the main
// module.
func TestFullPassRefutesAFormerEdgeTheFieldNoLongerWrites(t *testing.T) {
	root := nestedBuildFixture(t)
	writeFile(t, root, "third/dep/dep.go", `package dep

type Box struct{ N int }

var N = 2

func Make() Box {
	b := Box{N: 1}
	return b
}
`)
	writeFile(t, root, "use/use.go", `package use

import "example.com/dep"

func Use() int {
	b := dep.Make()
	return b.N + dep.N
}
`)
	g := useHandleGraph()
	for _, n := range []*graph.Node{
		{ID: "third/dep/dep.go", Kind: graph.KindFile, Name: "dep.go", FilePath: "third/dep/dep.go", StartLine: 1, EndLine: 10, Language: "go"},
		{ID: "third/dep/dep.go::Box", Kind: graph.KindType, Name: "Box", FilePath: "third/dep/dep.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "third/dep/dep.go::N", Kind: graph.KindVariable, Name: "N", FilePath: "third/dep/dep.go", StartLine: 5, EndLine: 5, Language: "go"},
		{ID: "third/dep/dep.go::Make", Kind: graph.KindFunction, Name: "Make", FilePath: "third/dep/dep.go", StartLine: 7, EndLine: 10, Language: "go"},
	} {
		g.AddNode(n)
	}
	const shared = "ext::go:example.com/dep::N"
	g.AddNode(&graph.Node{ID: shared, Kind: graph.KindVariable, Name: "N", FilePath: externalFilePath("example.com/dep"), Language: "go"})
	g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: shared, Kind: graph.EdgeReferences, FilePath: "use/use.go", Line: 7,
		Confidence: 1.0, Origin: graph.OriginLSPResolved, Meta: map[string]any{"semantic_source": "go-types"}})

	result, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.EdgesRefuted)
	refs := outEdges(g, "use/use.go::Use", graph.EdgeReferences)
	require.NotContains(t, refs, shared, "no use of this pass writes the former edge")
	require.NotContains(t, refs, "ext::go:example.com/dep::Box.N")
	require.Contains(t, refs, "third/dep/dep.go::N")
}

// Given a replace target whose field Box.N has the node
// third/dep/dep.go::Box.N, and a store holding the go-types edge from Use to
// ext::...::Box.N that a pass loading the module as a dependency wrote, when
// the full pass runs, then that edge is refuted and the in-repo field edge
// lands: formerExternalID names the field's owner as the external pass did.
func TestFullPassRefutesAFormerExternalFieldEdge(t *testing.T) {
	root := nestedBuildFixture(t)
	g := useHandleGraph()
	for _, n := range []*graph.Node{
		{ID: "third/dep/dep.go", Kind: graph.KindFile, Name: "dep.go", FilePath: "third/dep/dep.go", StartLine: 1, EndLine: 8, Language: "go"},
		{ID: "third/dep/dep.go::Box", Kind: graph.KindType, Name: "Box", FilePath: "third/dep/dep.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "third/dep/dep.go::Box.N", Kind: graph.KindField, Name: "N", FilePath: "third/dep/dep.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "third/dep/dep.go::Make", Kind: graph.KindFunction, Name: "Make", FilePath: "third/dep/dep.go", StartLine: 5, EndLine: 8, Language: "go"},
	} {
		g.AddNode(n)
	}
	const former = "ext::go:example.com/dep::Box.N"
	g.AddNode(&graph.Node{ID: former, Kind: graph.KindField, Name: "N", FilePath: externalFilePath("example.com/dep"), Language: "go"})
	g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: former, Kind: graph.EdgeReferences, FilePath: "use/use.go", Line: 7,
		Confidence: 1.0, Origin: graph.OriginLSPResolved, Meta: map[string]any{"semantic_source": "go-types"}})

	result, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.EdgesRefuted)
	refs := outEdges(g, "use/use.go::Use", graph.EdgeReferences)
	require.NotContains(t, refs, former)
	require.Contains(t, refs, "third/dep/dep.go::Box.N")
}

// Given a replace target whose function Close has a node and whose unnamed
// interface's method Close has none (an older pass, loading the module as a
// dependency, gave both the external node ext::...::Close), and a store
// holding this provider's edge from Use to that node, when the full pass
// runs, then the edge is refuted: the function's use lands on its node, and
// the method, an in-repo object without a node, writes no external edge.
func TestFullPassRefutesAFormerEdgeOfAnInRepoNameShare(t *testing.T) {
	root := nestedBuildFixture(t)
	writeFile(t, root, "third/dep/dep.go", `package dep

var Closer interface{ Close() int }

func Close() int { return 0 }
`)
	writeFile(t, root, "use/use.go", `package use

import "example.com/dep"

func Use() int {
	return dep.Closer.Close() + dep.Close()
}
`)
	g := useHandleGraph()
	for _, n := range []*graph.Node{
		{ID: "third/dep/dep.go", Kind: graph.KindFile, Name: "dep.go", FilePath: "third/dep/dep.go", StartLine: 1, EndLine: 5, Language: "go"},
		{ID: "third/dep/dep.go::Closer", Kind: graph.KindVariable, Name: "Closer", FilePath: "third/dep/dep.go", StartLine: 3, EndLine: 3, Language: "go"},
		{ID: "third/dep/dep.go::Close", Kind: graph.KindFunction, Name: "Close", FilePath: "third/dep/dep.go", StartLine: 5, EndLine: 5, Language: "go"},
	} {
		g.AddNode(n)
	}
	const shared = "ext::go:example.com/dep::Close"
	g.AddNode(&graph.Node{ID: shared, Kind: graph.KindFunction, Name: "Close", FilePath: externalFilePath("example.com/dep"), Language: "go"})
	g.AddEdge(&graph.Edge{From: "use/use.go::Use", To: shared, Kind: graph.EdgeCalls, FilePath: "use/use.go", Line: 6,
		Confidence: 1.0, Origin: graph.OriginLSPResolved, Meta: map[string]any{"semantic_source": "go-types"}})

	result, err := newTestProvider(t).EnrichRepoContext(context.Background(), g, "", root, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.EdgesRefuted)
	require.Equal(t, []string{"third/dep/dep.go::Close"}, outEdges(g, "use/use.go::Use", graph.EdgeCalls))
}

// Given a handle with a file under a nested module the build includes and a
// file outside the repository prefix, when planHandleRoots runs, then the
// reason is the unmappable path every time, whatever the map order.
func TestPlanHandleRootsReasonIgnoresMapOrder(t *testing.T) {
	root := nestedBuildFixture(t)
	files := map[string]struct{}{"r/third/dep/dep.go": {}, "elsewhere/x.go": {}}
	for range 64 {
		plan := planHandleRoots(root, root, "r", files, semantic.CheckoutCompilerScope{HandleRoots: true})
		require.True(t, plan.full)
		require.Equal(t, semantic.CompilerScopeReasonPathUnmappable, plan.reason)
	}
}

// Given a directory with a go.work and no go.mod inside the module, when the
// full and then the partial pass enrich its file, then both write the same
// rows: a go.work alone does not start a nested module.
func TestPartialPassCrossesAGoWorkOnlyDirectory(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/host")
	writeFile(t, root, "sub/go.work", "go 1.21\n\nuse ..\n")
	writeFile(t, root, "sub/s.go", "package sub\n\ntype S struct{}\n\nfunc New() S {\n\ts := S{}\n\treturn s\n}\n")
	p := newTestProvider(t)
	full := newFileBindingStore(graph.New())
	_, err := p.EnrichRepoContext(context.Background(), full, "", root, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"sub/s.go"}, full.files())

	partial := newFileBindingStore(graph.New())
	_, err = p.EnrichFilesContext(context.Background(), partial, "", root, []string{"sub/s.go"})
	require.NoError(t, err)
	require.Equal(t, full.rows["sub/s.go"], partial.rows["sub/s.go"])
}

// Given the nested module fixture, when the full pass runs and then the
// partial pass enriches the nested module's file, then the partial pass
// writes the rows the full pass wrote.
func TestFullThenPartialKeepsNestedModuleRows(t *testing.T) {
	root := nestedBuildFixture(t)
	store := newFileBindingStore(nestedBuildGraph())
	p := newTestProvider(t)
	_, err := p.EnrichRepoContext(context.Background(), store, "", root, nil)
	require.NoError(t, err)
	full := slices.Clone(store.rows["third/dep/dep.go"])
	require.NotEmpty(t, full)

	_, err = p.EnrichFilesContext(context.Background(), store, "", root, []string{"third/dep/dep.go"})
	require.NoError(t, err)
	require.Equal(t, full, store.rows["third/dep/dep.go"])
}

// Given a checkout pass whose handle-rooted load fails, when it retries the
// whole module, then the retry and its dependency index load the nested
// module the build includes.
func TestScopedThenFullRetryLoadsNestedModules(t *testing.T) {
	root := nestedBuildFixture(t)
	p := newTestProvider(t)
	var typed, meta [][]string
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if cfg.Mode&packages.NeedTypes == 0 {
			meta = append(meta, slices.Clone(patterns))
			return packages.Load(cfg, patterns...)
		}
		typed = append(typed, slices.Clone(patterns))
		if len(typed) == 1 {
			return nil, errors.New("handle-rooted load failed")
		}
		return packages.Load(cfg, patterns...)
	}
	result, err := runCheckoutScope(t, p, useHandleGraph(), root, semantic.CheckoutCompilerScope{HandleRoots: true})
	require.NoError(t, err)
	require.Equal(t, semantic.CompilerScopeReasonScopedThenFull, result.Compiler.ScopeReason)
	whole := []string{"./...", "example.com/dep/..."}
	require.Equal(t, whole, typed[len(typed)-1])
	require.Contains(t, meta, whole)
	require.Equal(t, 1, result.Compiler.NestedModulesLoaded)
}

// Given the nested module fixture, when the full pass runs, then the
// dependency metadata index loads the nested module's packages with the main
// module's, so it covers the dependencies only they import. (The externals
// walk of the roots' imports also reaches them: a use of text/scanner from a
// nested package nothing else imports kept its external node without them,
// so the index patterns are pinned here directly.)
func TestFullPassIndexesNestedModules(t *testing.T) {
	root := nestedBuildFixture(t)
	p := newTestProvider(t)
	var meta [][]string
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if cfg.Mode&packages.NeedTypes == 0 {
			meta = append(meta, slices.Clone(patterns))
		}
		return packages.Load(cfg, patterns...)
	}
	_, err := p.EnrichRepoContext(context.Background(), nestedBuildGraph(), "", root, nil)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"./...", "example.com/dep/..."}}, meta)
}

// Given a hand-written line directive in a file of the nested module the
// build includes, when a checkout pass plans the handle's roots, then it
// takes the whole-module load, which scans that package as a root.
func TestCheckoutLineDirectiveInNestedModuleTakesTheFullLoad(t *testing.T) {
	root := nestedBuildFixture(t)
	writeFile(t, root, "third/dep/gen.go", "package dep\n\n//line gen.tmpl:1\nfunc Gen() int { return 1 }\n")
	result, err := runCheckoutScope(t, newTestProvider(t), useHandleGraph(), root, semantic.CheckoutCompilerScope{HandleRoots: true})
	require.NoError(t, err)
	require.Equal(t, semantic.CompilerScopeFull, result.Compiler.Scope)
	require.Equal(t, semantic.CompilerScopeReasonNestedModule, result.Compiler.ScopeReason)
}

// hostWithDep writes a main module that requires example.com/dep at version
// and the go.mod of each named nested module.
func hostWithDep(t *testing.T, requireLine, replaces string, modules ...string) string {
	t.Helper()
	root := resolvedTempDir(t)
	writeFile(t, root, "go.mod", "module example.com/host\n\ngo 1.21\n\n"+requireLine+"\n\n"+replaces)
	for _, name := range modules {
		writeGoMod(t, filepath.Join(root, name), "example.com/"+filepath.Base(name))
	}
	return root
}

// GOWORK=auto selects the go.work at the load directory, as unset does.
func TestFindNestedBuildModulesGoworkAuto(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/host")
	writeGoMod(t, filepath.Join(root, "member"), "example.com/member")
	writeFile(t, root, "go.work", "go 1.21\n\nuse (\n\t.\n\t./member\n)\n")
	require.Equal(t, []string{"./member/..."}, findNestedBuildModules(root, nil, []string{"GOWORK=auto"}).patterns())
}

// A committed pass's overlay holds a replace target's go.mod the working
// copy deleted; the target is still in the build.
func TestFindNestedBuildModulesReadsTheCommittedGoMod(t *testing.T) {
	root := hostWithDep(t, "require example.com/dep v0.0.0", "replace example.com/dep => ./dep\n")
	writeFile(t, root, "dep/dep.go", "package dep\n")
	overlay := map[string][]byte{filepath.Join(root, "dep/go.mod"): []byte("module example.com/dep\n\ngo 1.21\n")}
	require.Empty(t, findNestedBuildModules(root, nil, []string{}).patterns(), "the working copy has no dep/go.mod")
	require.Equal(t, []string{"example.com/dep/..."}, findNestedBuildModules(root, overlay, []string{"GOWORK=off"}).patterns())
}

// In vendor mode (vendor/modules.txt and go 1.14 or later, or
// GOFLAGS=-mod=vendor) no replace target is in the build, on the full and the
// partial pass; GOFLAGS=-mod=mod or -mod=readonly turns vendor mode off.
func TestFindNestedBuildModulesVendorMode(t *testing.T) {
	root := nestedBuildFixture(t)
	writeFile(t, root, "vendor/modules.txt", "# example.com/dep v0.0.0 => ./third/dep\n## explicit\nexample.com/dep\n")
	for _, tc := range []struct {
		goflags string
		want    []string
	}{
		{goflags: "", want: nil},
		{goflags: "-mod=vendor", want: nil},
		{goflags: "-mod=mod", want: []string{"example.com/dep/..."}},
		{goflags: "-trimpath --mod=readonly", want: []string{"example.com/dep/..."}},
	} {
		require.ElementsMatch(t, tc.want, findNestedBuildModules(root, nil, []string{"GOFLAGS=" + tc.goflags}).patterns(), tc.goflags)
	}
	require.NoError(t, os.Remove(filepath.Join(root, "vendor/modules.txt")))
	require.Empty(t, findNestedBuildModules(root, nil, []string{"GOFLAGS=-mod=vendor"}).patterns())
	writeFile(t, root, "vendor/modules.txt", "# example.com/dep v0.0.0 => ./third/dep\n## explicit\nexample.com/dep\n")

	t.Setenv("GOFLAGS", "")
	p := newTestProvider(t)
	var typed, loaded [][]string
	p.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		if cfg.Mode&packages.NeedTypes != 0 {
			typed = append(typed, slices.Clone(patterns))
		}
		loaded = append(loaded, slices.Clone(patterns))
		return nil, nil
	}
	_, err := p.EnrichFilesContext(context.Background(), newFileBindingStore(graph.New()), "", root, []string{"third/dep/dep.go"})
	require.NoError(t, err)
	require.Empty(t, loaded, "the partial pass skips the replace target")
	_, _ = p.EnrichRepoContext(context.Background(), newFileBindingStore(graph.New()), "", root, nil)
	require.Equal(t, [][]string{{"./..."}}, typed, "the full pass loads the main module only")
}

// A versioned replace of the required version wins over the module's
// versionless replace; a versioned replace of another version does not.
func TestFindNestedBuildModulesVersionedReplaceWins(t *testing.T) {
	root := hostWithDep(t, "require example.com/dep v1.0.0",
		"replace example.com/dep => ./a\n\nreplace example.com/dep v1.0.0 => ./b\n", "a", "b")
	require.Equal(t, []string{"example.com/dep/..."}, findNestedBuildModules(root, nil, []string{}).patterns())
	require.Len(t, findNestedBuildModules(root, nil, []string{}), 1)
	for dir := range findNestedBuildModules(root, nil, []string{}) {
		require.Equal(t, filepath.Join(root, "b"), dir)
	}

	other := hostWithDep(t, "require example.com/dep v1.0.0",
		"replace example.com/dep => ./a\n\nreplace example.com/dep v1.1.0 => ./b\n", "a", "b")
	for dir := range findNestedBuildModules(other, nil, []string{}) {
		require.Equal(t, filepath.Join(other, "a"), dir)
	}
}

// A replace target or go.work member at the load directory itself or outside
// it is not a nested module.
func TestFindNestedBuildModulesSkipsTheLoadDirectoryAndOutside(t *testing.T) {
	outside := resolvedTempDir(t)
	writeGoMod(t, outside, "example.com/dep")
	root := hostWithDep(t, "require (\n\texample.com/dep v0.0.0\n\texample.com/self v0.0.0\n)",
		"replace example.com/dep => "+filepath.ToSlash(outside)+"\n\nreplace example.com/self => ./\n")
	require.Empty(t, findNestedBuildModules(root, nil, []string{}).patterns())

	writeFile(t, root, "go.work", "go 1.21\n\nuse (\n\t.\n\t"+filepath.ToSlash(outside)+"\n)\n")
	require.Empty(t, findNestedBuildModules(root, nil, []string{}).patterns())
}

// An absolute replace path through a symlink to the load directory names the
// nested directory below it.
func TestFindNestedBuildModulesThroughASymlink(t *testing.T) {
	root := resolvedTempDir(t)
	link := filepath.Join(resolvedTempDir(t), "link")
	require.NoError(t, os.Symlink(root, link))
	writeFile(t, root, "go.mod", "module example.com/host\n\ngo 1.21\n\nrequire example.com/dep v0.0.0\n\n"+
		"replace example.com/dep => "+filepath.ToSlash(filepath.Join(link, "dep"))+"\n")
	writeGoMod(t, filepath.Join(root, "dep"), "example.com/dep")
	modules := findNestedBuildModules(root, nil, []string{})
	require.Equal(t, []string{"example.com/dep/..."}, modules.patterns())
	for dir := range modules {
		require.Equal(t, filepath.Join(root, "dep"), dir)
	}
}

// Round 3.

// genHandleGraph is the handle of a checkout pass that changed
// third/dep/gen.go only.
func genHandleGraph() *graph.Graph {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "third/dep/gen.go", Kind: graph.KindFile, Name: "gen.go", FilePath: "third/dep/gen.go", StartLine: 1, EndLine: 4, Language: "go"})
	g.AddNode(&graph.Node{ID: "third/dep/gen.go::Gen", Kind: graph.KindFunction, Name: "Gen", FilePath: "third/dep/gen.go", StartLine: 4, EndLine: 4, Language: "go"})
	return g
}

// Given a provider whose line-directive cache was filled by an earlier
// checkout pass, when a later handle carries the nested module's file
// third/dep/gen.go after a directive was added to it (or removed), then the
// next handle-rooted pass over use/use.go sees the change: the whole-module
// load for the added directive, the handle roots after the removal.
func TestCheckoutLineDirectiveCacheFollowsNestedFiles(t *testing.T) {
	const withDirective = "package dep\n\n//line gen.tmpl:1\nfunc Gen() int { return 1 }\n"
	const without = "package dep\n\n// Gen is generated.\nfunc Gen() int { return 1 }\n"
	scope := semantic.CheckoutCompilerScope{HandleRoots: true}
	for _, tc := range []struct {
		name          string
		before, after string
		first, last   string
	}{
		{name: "added", before: without, after: withDirective, first: semantic.CompilerScopeHandleRoots, last: semantic.CompilerScopeFull},
		{name: "removed", before: withDirective, after: without, first: semantic.CompilerScopeFull, last: semantic.CompilerScopeHandleRoots},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := nestedBuildFixture(t)
			writeFile(t, root, "third/dep/gen.go", tc.before)
			p := newTestProvider(t)
			first, err := runCheckoutScope(t, p, useHandleGraph(), root, scope)
			require.NoError(t, err)
			require.Equal(t, tc.first, first.Compiler.Scope)

			writeFile(t, root, "third/dep/gen.go", tc.after)
			nested, err := runCheckoutScope(t, p, genHandleGraph(), root, scope)
			require.NoError(t, err)
			require.Equal(t, semantic.CompilerScopeReasonNestedModule, nested.Compiler.ScopeReason)

			last, err := runCheckoutScope(t, p, useHandleGraph(), root, scope)
			require.NoError(t, err)
			require.Equal(t, tc.last, last.Compiler.Scope)
		})
	}
}

// Given a required module replaced by a directory "./..." ignores, when the
// build list is read and the full pass runs, then the target is not in the
// build: no pass loads it, so checkout and full passes agree.
func TestReplaceTargetUnderAnIgnoredDirectoryIsOutsideTheBuild(t *testing.T) {
	for _, dir := range []string{"_tools/dep", "testdata/dep", ".hidden/dep"} {
		t.Run(dir, func(t *testing.T) {
			root := nestedBuildFixture(t)
			writeFile(t, root, "go.mod", "module example.com/host\n\ngo 1.21\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./"+dir+"\n")
			writeGoMod(t, filepath.Join(root, dir), "example.com/dep")
			writeFile(t, root, dir+"/dep.go", readFixture(t, root, "third/dep/dep.go"))
			require.NoError(t, os.RemoveAll(filepath.Join(root, "third")))
			require.Empty(t, findNestedBuildModules(root, nil, []string{}).patterns())

			store := newFileBindingStore(graph.New())
			result, err := newTestProvider(t).EnrichRepoContext(context.Background(), store, "", root, nil)
			require.NoError(t, err)
			require.Zero(t, result.Compiler.NestedModulesLoaded)
			require.NotContains(t, store.files(), dir+"/dep.go")
		})
	}
}

// A committed pass's overlay can hold a go.work and a vendor/modules.txt the
// working copy lacks; both decide the build.
func TestFindNestedBuildModulesReadsCommittedWorkspaceAndVendorFiles(t *testing.T) {
	root := hostWithDep(t, "require example.com/dep v0.0.0", "replace example.com/dep => ./dep\n", "dep", "member")
	work := map[string][]byte{filepath.Join(root, "go.work"): []byte("go 1.21\n\nuse (\n\t.\n\t./member\n)\n")}
	require.Equal(t, []string{"example.com/dep/...", "./member/..."},
		findNestedBuildModules(root, work, []string{}).patterns())

	vendor := map[string][]byte{filepath.Join(root, "vendor", "modules.txt"): []byte("# example.com/dep v0.0.0 => ./dep\n")}
	require.Empty(t, findNestedBuildModules(root, vendor, []string{}).patterns())
	require.Equal(t, []string{"example.com/dep/..."}, findNestedBuildModules(root, nil, []string{}).patterns())
}

// A nested module whose go.mod only a committed pass's overlay holds still
// bounds the partial pass's packages.
func TestNestedModuleRootReadsTheOverlay(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/host")
	writeFile(t, root, "dep/sub/s.go", "package sub\n")
	overlay := map[string][]byte{filepath.Join(root, "dep", "go.mod"): []byte("module example.com/dep\n\ngo 1.21\n")}
	require.Equal(t, filepath.Join(root, "dep"), nestedModuleRoot(root, filepath.Join(root, "dep", "sub"), overlay))
	require.Empty(t, nestedModuleRoot(root, filepath.Join(root, "dep", "sub"), nil))
}

// Vendor mode by default needs go 1.14 for a module and go 1.22 for a
// workspace; a release-candidate go line parses.
func TestFindNestedBuildModulesVendorByGoVersion(t *testing.T) {
	for _, tc := range []struct {
		name, goLine, work string
		want               []string
	}{
		{name: "module go1.13", goLine: "1.13", want: []string{"example.com/dep/..."}},
		{name: "module go1.22rc1", goLine: "1.22rc1"},
		{name: "workspace go1.21", goLine: "1.21", work: "1.21", want: []string{"example.com/dep/...", "./member/..."}},
		{name: "workspace go1.22", goLine: "1.21", work: "1.22", want: []string{"./member/..."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := resolvedTempDir(t)
			writeFile(t, root, "go.mod", "module example.com/host\n\ngo "+tc.goLine+"\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n")
			writeGoMod(t, filepath.Join(root, "dep"), "example.com/dep")
			writeGoMod(t, filepath.Join(root, "member"), "example.com/member")
			writeFile(t, root, "vendor/modules.txt", "# example.com/dep v0.0.0 => ./dep\n")
			if tc.work != "" {
				writeFile(t, root, "go.work", "go "+tc.work+"\n\nuse (\n\t.\n\t./member\n)\n")
			}
			require.ElementsMatch(t, tc.want, findNestedBuildModules(root, nil, []string{"GOFLAGS="}).patterns())
		})
	}
}

// Given a go.work whose member's module path sorts before the host's, when
// a checkout pass maps the handle's uses through the layer below, then a
// call into another host package keeps its in-repo edge: every main module
// counts, not only the first one seen.
func TestCheckoutPassMapsEveryWorkspaceModule(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/zzz")
	writeFile(t, root, "go.work", "go 1.21\n\nuse (\n\t.\n\t./member\n)\n")
	writeGoMod(t, filepath.Join(root, "member"), "example.com/aaa")
	writeFile(t, root, "member/m.go", "package aaa\n\nfunc M() int { return 1 }\n")
	writeFile(t, root, "a/a.go", "package a\n\nimport (\n\t\"example.com/aaa\"\n\t\"example.com/zzz/b\"\n)\n\nfunc A() int {\n\treturn b.B() + aaa.M()\n}\n")
	writeFile(t, root, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")
	handle := graph.New()
	handle.AddNode(&graph.Node{ID: "a/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "a/a.go", StartLine: 1, EndLine: 10, Language: "go"})
	handle.AddNode(&graph.Node{ID: "a/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "a/a.go", StartLine: 8, EndLine: 10, Language: "go"})
	reader := &recordingDeclarationReader{nodes: map[string][]*graph.Node{
		"b/b.go": {
			{ID: "b/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "b/b.go", StartLine: 1, EndLine: 3, Language: "go"},
			{ID: "b/b.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "b/b.go", StartLine: 3, EndLine: 3, Language: "go"},
		},
		"member/m.go": {
			{ID: "member/m.go", Kind: graph.KindFile, Name: "m.go", FilePath: "member/m.go", StartLine: 1, EndLine: 3, Language: "go"},
			{ID: "member/m.go::M", Kind: graph.KindFunction, Name: "M", FilePath: "member/m.go", StartLine: 3, EndLine: 3, Language: "go"},
		},
	}}
	_, err := runCheckoutScope(t, newTestProvider(t), handle, root, semantic.CheckoutCompilerScope{HandleRoots: true, Declarations: reader})
	require.NoError(t, err)
	require.Equal(t, []string{"b/b.go::B", "member/m.go::M"}, outEdges(handle, "a/a.go::A", graph.EdgeCalls))
}

// Given a build module (third/dep) inside a nested module outside the build
// (third), when the line-directive scan and the nested module walk run, then
// they reach third/dep: its directive takes the whole-module load, a
// directive in third itself adds nothing, and a module below third is
// counted as skipped.
func TestNestedWalksCrossAModuleOutsideTheBuild(t *testing.T) {
	root := nestedBuildFixture(t)
	writeGoMod(t, filepath.Join(root, "third"), "example.com/third")
	writeFile(t, root, "third/t.go", "package third\n\n//line t.tmpl:1\nfunc T() int { return 1 }\n")
	scope := semantic.CheckoutCompilerScope{HandleRoots: true}
	result, err := runCheckoutScope(t, newTestProvider(t), useHandleGraph(), root, scope)
	require.NoError(t, err)
	require.Equal(t, semantic.CompilerScopeHandleRoots, result.Compiler.Scope, "a directive outside the build adds nothing")
	require.Empty(t, result.Compiler.ScopeReason)

	writeFile(t, root, "third/dep/gen.go", "package dep\n\n//line gen.tmpl:1\nfunc Gen() int { return 1 }\n")
	result, err = runCheckoutScope(t, newTestProvider(t), useHandleGraph(), root, scope)
	require.NoError(t, err)
	require.Equal(t, semantic.CompilerScopeFull, result.Compiler.Scope)
	require.Equal(t, semantic.CompilerScopeReasonNestedModule, result.Compiler.ScopeReason)

	writeGoMod(t, filepath.Join(root, "third/other"), "example.com/other")
	full, err := newTestProvider(t).EnrichRepoContext(context.Background(), nestedBuildGraph(), "", root, nil)
	require.NoError(t, err)
	require.Equal(t, 1, full.Compiler.NestedModulesLoaded)
	require.Equal(t, 4, full.Compiler.NestedModulesSkipped, "loose, unreq, third and third/other")
}

// Round 4.

// Given a go.work at the load directory that uses ./_tools/x, when the build
// list is read and the full pass runs, then the member is in the build and
// its file gets rows: only replace targets under an ignored directory are
// left out.
func TestGoWorkMemberUnderAnIgnoredDirectoryLoads(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/host")
	writeFile(t, root, "host.go", "package host\n\ntype H struct{}\n\nvar V = H{}\n")
	writeFile(t, root, "go.work", "go 1.21\n\nuse (\n\t.\n\t./_tools/x\n)\n")
	writeGoMod(t, filepath.Join(root, "_tools/x"), "example.com/x")
	writeFile(t, root, "_tools/x/x.go", "package x\n\ntype X struct{}\n\nvar V = X{}\n")
	t.Setenv("GOWORK", "")
	require.Equal(t, []string{"./_tools/x/..."}, findNestedBuildModules(root, nil, []string{}).patterns())

	store := newFileBindingStore(graph.New())
	result, err := newTestProvider(t).EnrichRepoContext(context.Background(), store, "", root, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"_tools/x/x.go", "host.go"}, store.files())
	require.Equal(t, 1, result.Compiler.NestedModulesLoaded)
}

// Given no line-directive cache yet, when a nested-module refresh runs for a
// file with a directive, then it scans the module and installs the result,
// and a later warm-up does not replace it.
func TestNestedLineDirectiveRefreshScansWithoutACache(t *testing.T) {
	root := nestedBuildFixture(t)
	gen := filepath.Join(root, "third/dep/gen.go")
	writeFile(t, root, "third/dep/gen.go", "package dep\n\n//line gen.tmpl:1\nfunc Gen() int { return 1 }\n")
	p := newTestProvider(t)
	digest := goManifestDigest(root)
	p.refreshNestedLineDirectives(root, digest, map[string]struct{}{gen: {}})
	cached := func() map[string]map[string]struct{} {
		p.scopeMu.Lock()
		defer p.scopeMu.Unlock()
		return p.checkoutCacheLocked(root, digest).lineFiles
	}
	require.Contains(t, cached(), "third/dep")

	writeFile(t, root, "third/dep/gen.go", "package dep\n\nfunc Gen() int { return 1 }\n")
	p.prewarmLineDirectives(root, digest)
	require.Contains(t, cached(), "third/dep", "the warm-up does not replace the installed scan")
}

// Given a provider without tests and a filled line-directive cache, when a
// nested handle carries a _test.go of the replace target that gained a
// directive, then the next use/use.go pass stays handle-rooted: test files
// are not loaded, so their directives are not recorded.
func TestNestedLineDirectiveRefreshSkipsTestFiles(t *testing.T) {
	root := nestedBuildFixture(t)
	scope := semantic.CheckoutCompilerScope{HandleRoots: true}
	p := newTestProvider(t)
	first, err := runCheckoutScope(t, p, useHandleGraph(), root, scope)
	require.NoError(t, err)
	require.Equal(t, semantic.CompilerScopeHandleRoots, first.Compiler.Scope)

	writeFile(t, root, "third/dep/dep_test.go", "package dep\n\n//line gen.tmpl:1\nfunc helper() int { return 1 }\n")
	handle := graph.New()
	handle.AddNode(&graph.Node{ID: "third/dep/dep_test.go", Kind: graph.KindFile, Name: "dep_test.go", FilePath: "third/dep/dep_test.go", StartLine: 1, EndLine: 4, Language: "go"})
	nested, err := runCheckoutScope(t, p, handle, root, scope)
	require.NoError(t, err)
	require.Equal(t, semantic.CompilerScopeReasonNestedModule, nested.Compiler.ScopeReason)

	last, err := runCheckoutScope(t, p, useHandleGraph(), root, scope)
	require.NoError(t, err)
	require.Equal(t, semantic.CompilerScopeHandleRoots, last.Compiler.Scope)
}
