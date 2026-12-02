package goanalysis

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/semantic"
	_ "modernc.org/sqlite"
)

var rebuildAccuracyConfig = flag.String("rebuild-accuracy-config", "", "local-only P0 accuracy recipe")

const rebuildHarness = "internal/semantic/goanalysis/rebuild_accuracy_test.go"

// SavedGraph, with SavedOracle, names a directory holding the
// gortex-nodes.jsonl and gortex-edges.jsonl of an earlier saved-oracle run;
// the run classifies that graph instead of indexing (measurement changes only).
// Provider, with SavedOracle and no SavedGraph, also runs the go-types
// provider at full scope on the indexed graph (off by default).
// ExpectUsageReferences fails a saved-oracle run whose find_usages-view
// reference precision or recall differs from these counts' by more than
// rebuildUsageTolerance.
// InputCommit names the corpus commit the recipe measures (required).
// Harness is the corpus path of this harness file when the corpus is Gortex
// itself (rebuildHarness): the compiler sees it as an ignored stub and the
// index excludes it. Other corpora leave it empty.
// ProviderTests sets the provider phase's includeTest; absent means true.
// InputManifest, when set, names a JSON list of the corpus files (path,
// bytes, sha256) that Root must match (rebuildCheckManifest).
// BuildTags, GOOS and CGOEnabled ("", "0" or "1") set the build of every
// package load, the compiler oracle's included (rebuildPackagesLoad); empty
// leaves the go command's default. A saved-oracle run should use the
// settings its oracle was built with.
// TS7Binary (the native TypeScript 7.0.2 tsc) and TS7Project (a project
// root holding tsconfig.json, equal to Root) drive the opt-in TypeScript 7
// reference run, TestRebuildTS7Reference (rebuild_ts7_test.go);
// TS7TimeoutSeconds bounds it (default 3600).
// IndexOnly only indexes Root and writes the native graph and
// execution.json, for a corpus another oracle measures (the TypeScript 7
// reference run): no Go program, compiler oracle, CodeGraph, SavedOracle,
// SavedGraph or Provider.
// With Provider, these are off by default:
//   - FallbackCounts counts the Go files the provider's loads leave to the
//     heuristic graph and their edges (rebuildFallback);
//   - EditProbe times the per-file entry on the largest packages, alone and
//     with their importers (rebuildEditProbe);
//   - ProviderRepeat runs a second provider pass on a copy of the indexed
//     graph and compares the provider edge sets (rebuildProviderRepeat). The
//     copy doubles the indexed graph in memory during the first pass, and the
//     first pass's edge set is held during the second: small corpora only;
//   - ProviderEdgeDump writes every edge in the store after the full provider
//     pass to provider-edges.jsonl. It is omitted from the recorded recipe
//     when off, so outputs without it stay unchanged;
//   - ProviderSameSiteVariant measures the enriched usage edges without the
//     other sources' edges that sit at a provider edge's site but name another
//     target (rebuildSameSiteVariant). It is omitted from the recorded recipe
//     when off, so outputs without it stay unchanged;
//   - ProviderPairAwareDrop measures the enriched usage edges without those
//     same-site edges whose caller, target and kind no provider edge has on
//     any line (rebuildPairAwareVariant), and records pair-level rates
//     (rebuildPairRates) for every usage score of the run. It is omitted from
//     the recorded recipe when off, so outputs without it stay unchanged.
type rebuildOptions struct {
	Root, Out, CodeGraph, SourceSHA, InputCommit, SavedOracle, SavedGraph string
	Harness, InputManifest, GOOS, CGOEnabled, TS7Binary, TS7Project       string
	TS7TimeoutSeconds                                                     int
	BuildTags                                                             []string
	Provider, FallbackCounts, EditProbe, ProviderRepeat, IndexOnly        bool
	ProviderTests                                                         *bool
	ExpectUsageReferences                                                 *rebuildCounts
	ProviderEdgeDump                                                      bool `json:",omitempty"`
	ProviderSameSiteVariant                                               bool `json:",omitempty"`
	ProviderPairAwareDrop                                                 bool `json:",omitempty"`
}

// rebuildCheckRecipe refuses a recipe without a corpus commit, an IndexOnly
// recipe with a compiler-side field, a CGOEnabled other than "", "0" or "1",
// a Gortex corpus whose recipe does not name the harness file, and a named
// harness file the corpus does not hold.
func rebuildCheckRecipe(opts rebuildOptions) error {
	if opts.InputCommit == "" {
		return errors.New("recipe needs InputCommit")
	}
	if opts.IndexOnly && (opts.Provider || opts.SavedOracle != "" || opts.SavedGraph != "" || opts.CodeGraph != "") {
		return errors.New("recipe IndexOnly takes no Provider, SavedOracle, SavedGraph or CodeGraph")
	}
	if opts.CGOEnabled != "" && opts.CGOEnabled != "0" && opts.CGOEnabled != "1" {
		return fmt.Errorf("recipe CGOEnabled %q: want \"\", \"0\" or \"1\"", opts.CGOEnabled)
	}
	if opts.Harness == "" {
		if _, err := os.Stat(filepath.Join(opts.Root, filepath.FromSlash(rebuildHarness))); err == nil {
			return fmt.Errorf("the corpus holds %s: a Gortex recipe must name it as Harness", rebuildHarness)
		}
		return nil
	}
	if _, err := os.Stat(filepath.Join(opts.Root, filepath.FromSlash(opts.Harness))); err != nil {
		return fmt.Errorf("recipe Harness %s: %w", opts.Harness, err)
	}
	return nil
}

// rebuildCheckSavedBuild refuses a saved-oracle recipe whose BuildTags, GOOS
// or CGOEnabled differ from the recipe in the saved oracle's execution.json
// (a field it lacks is the default), since the saved compiler facts were
// built with those. ProviderTests is not compared: the oracle's provider in
// TestRebuildGoLinkAccuracy always loads test files (includeTest=true).
func rebuildCheckSavedBuild(opts rebuildOptions) error {
	data, err := os.ReadFile(filepath.Join(opts.SavedOracle, "execution.json"))
	if err != nil {
		return fmt.Errorf("saved oracle recipe: %w", err)
	}
	var saved struct {
		Recipe rebuildOptions `json:"recipe"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("saved oracle recipe %s: %w", opts.SavedOracle, err)
	}
	if got := saved.Recipe; !slices.Equal(got.BuildTags, opts.BuildTags) || got.GOOS != opts.GOOS || got.CGOEnabled != opts.CGOEnabled {
		return fmt.Errorf("saved oracle %s was built with tags %v, GOOS %q, CGO_ENABLED %q; the recipe asks for tags %v, GOOS %q, CGO_ENABLED %q", opts.SavedOracle, got.BuildTags, got.GOOS, got.CGOEnabled, opts.BuildTags, opts.GOOS, opts.CGOEnabled)
	}
	return nil
}

// rebuildManifestFile is one entry of an input manifest.
type rebuildManifestFile struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// rebuildCheckManifest checks that every file the manifest lists is in root
// with the listed size and sha256, and returns the .go files under root the
// manifest does not list (the harness file aside), sorted.
func rebuildCheckManifest(root, manifest, harness string) ([]string, error) {
	data, err := os.ReadFile(manifest)
	if err != nil {
		return nil, err
	}
	var files []rebuildManifestFile
	if err := json.Unmarshal(data, &files); err != nil {
		return nil, fmt.Errorf("input manifest %s: %w", manifest, err)
	}
	listed := make(map[string]bool, len(files))
	for _, f := range files {
		listed[f.Path] = true
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Path)))
		if err != nil {
			return nil, fmt.Errorf("input manifest file %s: %w", f.Path, err)
		}
		sum := sha256.Sum256(content)
		if int64(len(content)) != f.Bytes || hex.EncodeToString(sum[:]) != f.SHA256 {
			return nil, fmt.Errorf("input manifest file %s: %d bytes, sha256 %x; manifest has %d bytes, sha256 %s", f.Path, len(content), sum, f.Bytes, f.SHA256)
		}
	}
	var extra []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel := relativePath(path, root)
		if strings.HasSuffix(rel, ".go") && !listed[rel] && rel != harness {
			extra = append(extra, rel)
		}
		return nil
	})
	sort.Strings(extra)
	return extra, err
}

// rebuildProviderTests is the provider phase's includeTest.
func rebuildProviderTests(opts rebuildOptions) bool {
	return opts.ProviderTests == nil || *opts.ProviderTests
}

// rebuildIndexExcludes is the native index's exclude list: the built-ins,
// plus the harness file when the corpus holds it.
func rebuildIndexExcludes(harness string) []string {
	out := append([]string(nil), excludes.Builtin...)
	if harness != "" {
		out = append(out, harness)
	}
	return out
}

// rebuildUsageTolerance is the allowed gap between a run's find_usages-view
// reference precision or recall and ExpectUsageReferences: 0.001 is 0.1
// percentage points. The Python replay is harness-exact, so the expected gap
// is zero; the margin only absorbs rounding in the recorded expectation.
const rebuildUsageTolerance = 0.001

type rebuildRelation struct {
	Kind    graph.EdgeKind `json:"kind"`
	Source  string         `json:"source"`
	File    string         `json:"file"`
	Line    int            `json:"line"`
	Target  string         `json:"target"`
	Aliases []string       `json:"aliases,omitempty"`
}
type rebuildCounts struct {
	Agree           int `json:"agree"`
	DifferentTarget int `json:"different_target"`
	HeuristicOnly   int `json:"heuristic_only"`
	CompilerOnly    int `json:"compiler_only"`
}
type rebuildDeclaration struct {
	ID, File, Name, Kind, Owner      string
	Line, Column, StartLine, EndLine int
}

func rebuildSite(r rebuildRelation) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", r.Kind, r.Source, r.File, r.Line)
}
func rebuildCompare(h, c []rebuildRelation) (map[graph.EdgeKind]rebuildCounts, int) {
	type group struct {
		kind graph.EdgeKind
		h, c map[string]bool
	}
	groups := map[string]*group{}
	duplicates := 0
	for side, relations := range [][]rebuildRelation{h, c} {
		for _, r := range relations {
			key := rebuildSite(r)
			g := groups[key]
			if g == nil {
				g = &group{kind: r.Kind, h: map[string]bool{}, c: map[string]bool{}}
				groups[key] = g
			}
			targets := g.h
			if side == 1 {
				targets = g.c
			}
			if targets[r.Target] {
				duplicates++
			}
			targets[r.Target] = true
		}
	}
	out := map[graph.EdgeKind]rebuildCounts{}
	for _, g := range groups {
		v := out[g.kind]
		nh, nc := 0, 0
		for target := range g.h {
			if g.c[target] {
				v.Agree++
			} else {
				nh++
			}
		}
		for target := range g.c {
			if !g.h[target] {
				nc++
			}
		}
		different := min(nh, nc)
		v.DifferentTarget += different
		v.HeuristicOnly += nh - different
		v.CompilerOnly += nc - different
		out[g.kind] = v
	}
	for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeImplements} {
		if _, ok := out[kind]; !ok {
			out[kind] = rebuildCounts{}
		}
	}
	return out, duplicates
}
func rebuildJSON(t *testing.T, path string, value any) {
	t.Helper()
	b, e := json.MarshalIndent(value, "", "  ")
	require.NoError(t, e)
	require.NoError(t, os.WriteFile(path, b, 0600))
}
func rebuildJSONL[T any](t *testing.T, path string, rs []T) {
	t.Helper()
	f, e := os.Create(path)
	require.NoError(t, e)
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, r := range rs {
		require.NoError(t, enc.Encode(r))
	}
	require.NoError(t, f.Close())
}
func rebuildReadJSONL[T any](t *testing.T, path string) []*T {
	t.Helper()
	f, e := os.Open(path)
	require.NoError(t, e)
	defer f.Close()
	out := []*T{}
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for s.Scan() {
		r := new(T)
		require.NoError(t, json.Unmarshal(s.Bytes(), r))
		out = append(out, r)
	}
	require.NoError(t, s.Err())
	return out
}
func rebuildReadRelations(t *testing.T, path string) []rebuildRelation {
	t.Helper()
	f, e := os.Open(path)
	require.NoError(t, e)
	defer f.Close()
	out := []rebuildRelation{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		var r rebuildRelation
		require.NoError(t, json.Unmarshal(s.Bytes(), &r))
		out = append(out, r)
	}
	require.NoError(t, s.Err())
	return out
}
func rebuildSort(rs []rebuildRelation) {
	sort.Slice(rs, func(i, j int) bool {
		a, b := rebuildSite(rs[i]), rebuildSite(rs[j])
		if a != b {
			return a < b
		}
		return rs[i].Target < rs[j].Target
	})
}
func rebuildSupported(k graph.EdgeKind) bool {
	return k == graph.EdgeCalls || k == graph.EdgeReferences || k == graph.EdgeImplements
}

// rebuildUsageKinds is the Go-relevant part of query.isUsageEdgeKind
// (internal/query/engine.go:2147), the edge kinds find_usages returns. The
// rest of that set (imports, re-exports, DI, config and infrastructure kinds)
// never lands on a Go declaration. The control
// "find-usages-kinds-match-query" checks this copy against the query.
var rebuildUsageKinds = map[graph.EdgeKind]bool{
	graph.EdgeCalls: true, graph.EdgeReferences: true, graph.EdgeInstantiates: true,
	graph.EdgeReturns: true, graph.EdgeTypedAs: true, graph.EdgeReads: true, graph.EdgeWrites: true,
	graph.EdgeImplements: true, graph.EdgeExtends: true, graph.EdgeComposes: true,
}

// rebuildUsageEdges is the find_usages view of edges: the kinds the
// harness already measures (calls, references, implements) stay as they are,
// and every other usage kind counts as a reference, whatever its target
// kind. The comparison is per site, so a wrong target of a reads or writes
// edge counts against precision just as a right one counts toward recall.
// Other kinds pass through unchanged and stay unmeasured. The input edges
// are not changed. rebuildClassify still compares references only from
// function and method sources, so typed_as edges from fields or params,
// composes and extends are counted under references:non_callable_source,
// not measured.
func rebuildUsageEdges(edges []*graph.Edge) []*graph.Edge {
	out := make([]*graph.Edge, 0, len(edges))
	for _, e := range edges {
		if rebuildSupported(e.Kind) || !rebuildUsageKinds[e.Kind] {
			out = append(out, e)
			continue
		}
		c := *e
		c.Kind = graph.EdgeReferences
		out = append(out, &c)
	}
	return out
}

// rebuildTargetGroup puts a relation target in "local_param" (a local or
// parameter declaration) or "package_level" (any other declaration, or an
// external ext:: target). It returns "" for a target that is neither.
func rebuildTargetGroup(target string, declared map[string]rebuildDeclaration) string {
	d, ok := declared[target]
	switch {
	case ok && (d.Kind == "local" || d.Kind == "param"):
		return "local_param"
	case ok || strings.HasPrefix(target, "ext::"):
		return "package_level"
	default:
		return ""
	}
}

// rebuildRate is a kind's counts with precision agree/(agree+different+
// heuristic-only) and recall agree/(agree+different+compiler-only); a rate
// whose denominator is zero is 0.
type rebuildRate struct {
	rebuildCounts
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
}

func rebuildRateOf(c rebuildCounts) rebuildRate {
	r := rebuildRate{rebuildCounts: c}
	if n := c.Agree + c.DifferentTarget + c.HeuristicOnly; n > 0 {
		r.Precision = float64(c.Agree) / float64(n)
	}
	if n := c.Agree + c.DifferentTarget + c.CompilerOnly; n > 0 {
		r.Recall = float64(c.Agree) / float64(n)
	}
	return r
}

// rebuildReferenceSplit compares the reference relations of each target
// group on their own, with the same per-site comparison as rebuildCompare.
// A target in neither group is left out of both.
func rebuildReferenceSplit(h, c []rebuildRelation, declared map[string]rebuildDeclaration) map[string]rebuildRate {
	out := map[string]rebuildRate{}
	for _, group := range []string{"package_level", "local_param"} {
		var hg, cg []rebuildRelation
		for _, r := range h {
			if r.Kind == graph.EdgeReferences && rebuildTargetGroup(r.Target, declared) == group {
				hg = append(hg, r)
			}
		}
		for _, r := range c {
			if r.Kind == graph.EdgeReferences && rebuildTargetGroup(r.Target, declared) == group {
				cg = append(cg, r)
			}
		}
		counts, _ := rebuildCompare(hg, cg)
		out[group] = rebuildRateOf(counts[graph.EdgeReferences])
	}
	return out
}

// These definitions come only from compiler AST/objects, not graph survival.
func rebuildCompilerDeclarations(program compilerProgram, root string) ([]rebuildDeclaration, map[types.Object]string, map[string]*graph.Node) {
	declarations := map[string]rebuildDeclaration{}
	objects := map[types.Object]string{}
	nodes := map[string]*graph.Node{}
	for _, pkg := range program.pkgs {
		if pkg == nil || pkg.TypesInfo == nil {
			continue
		}
		contexts := buildGoDefinitionContexts(pkg.Syntax)
		funcs := map[*ast.Ident]*ast.FuncDecl{}
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok {
					funcs[fn.Name] = fn
				}
			}
		}
		for ident, obj := range pkg.TypesInfo.Defs {
			if obj == nil || ident.Pos() == token.NoPos || ident.Name == "_" {
				continue
			}
			pos := program.fset.Position(ident.Pos())
			file := relativePath(pos.Filename, root)
			if file == "" {
				continue
			}
			id := fmt.Sprintf("go:%s:%d:%d:%s", file, pos.Line, pos.Column, ident.Name)
			context := contexts[ident]
			kind := graph.KindVariable
			best := int(^uint(0) >> 1)
			for candidate, rank := range goDefinitionKindRanks(obj, context) {
				if rank < best {
					kind = candidate
					best = rank
				}
			}
			if context.role == goDefinitionReceiver {
				// Same group on every head, with or without receiver nodes.
				kind = graph.KindParam
			}
			if _, ok := obj.(*types.PkgName); ok {
				continue
			}
			d := rebuildDeclaration{ID: id, File: file, Name: ident.Name, Kind: string(kind), Owner: goDefinitionExpectedOwner(obj, context), Line: pos.Line, Column: pos.Column, StartLine: pos.Line, EndLine: pos.Line}
			if fn := funcs[ident]; fn != nil {
				d.StartLine = program.fset.Position(fn.Pos()).Line
				d.EndLine = program.fset.Position(fn.End()).Line
			}
			declarations[id] = d
			objects[obj] = id
			nodes[id] = &graph.Node{ID: id, FilePath: file, Name: ident.Name, Kind: kind, Language: "go", StartLine: d.StartLine, EndLine: d.EndLine, StartColumn: pos.Column}
		}
	}
	// Imports may carry distinct instantiated/export-data object pointers. Their
	// source positions still identify the same local compiler declaration.
	for _, pkg := range program.pkgs {
		if pkg == nil || pkg.TypesInfo == nil {
			continue
		}
		for _, obj := range pkg.TypesInfo.Uses {
			if obj == nil || obj.Pos() == token.NoPos {
				continue
			}
			pos := program.fset.Position(obj.Pos())
			file := relativePath(pos.Filename, root)
			if file == "" {
				continue
			}
			id := fmt.Sprintf("go:%s:%d:%d:%s", file, pos.Line, pos.Column, obj.Name())
			if _, ok := declarations[id]; ok {
				objects[obj] = id
			}
		}
	}
	out := make([]rebuildDeclaration, 0, len(declarations))
	for _, d := range declarations {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, objects, nodes
}
func rebuildProject(t *testing.T, program compilerProgram, root string) ([]rebuildRelation, []rebuildDeclaration, map[string]any) {
	t.Helper()
	decls, objects, nodes := rebuildCompilerDeclarations(program, root)
	byFile := map[string][]*graph.Node{}
	for _, n := range nodes {
		byFile[n.FilePath] = append(byFile[n.FilePath], n)
	}
	pairs := missingImplementationPairs(objects, nodes)
	empty := graph.New()
	externals := newExternalsAttribution(empty, program.pkgs, "p0-compiler-projection", "", root, nil)
	projection, stats, e := projectGoUsesAndReleaseCompilerStateWithStats(context.Background(), program.pkgs, program.fset, root, "", buildFileFuncIndexes(byFile), objects, externals)
	require.NoError(t, e)
	defer projection.release()
	facts := make([]rebuildRelation, 0, projection.len()+len(pairs))
	unsupported := map[graph.EdgeKind]int{}
	for _, uses := range projection.packages {
		for _, u := range uses {
			if u.kind == "" {
				unsupported[u.kind]++
				continue
			}
			r := rebuildRelation{Kind: u.kind, Source: u.callerID, File: u.graphPath, Line: u.line, Target: u.targetNodeID}
			if u.external != nil {
				r.Aliases = append([]string(nil), u.external.stubTargets[:]...)
			}
			facts = append(facts, r)
		}
	}
	for _, pair := range pairs {
		n := nodes[pair.from]
		require.NotNil(t, n)
		facts = append(facts, rebuildRelation{Kind: graph.EdgeImplements, Source: pair.from, File: n.FilePath, Line: n.StartLine, Target: pair.to})
	}
	require.Empty(t, empty.AllNodes(), "projection must not apply external/enrichment nodes")
	require.Empty(t, empty.AllEdges(), "projection must not apply enrichment edges")
	rebuildSort(facts)
	return facts, decls, map[string]any{"packages_scanned": stats.packagesScanned, "packages_skipped": stats.packagesSkipped, "idents_scanned": stats.identsScanned, "idents_skipped": stats.identsSkipped, "unsupported_object_kinds": unsupported, "definition_objects": len(objects), "declarations": len(decls), "implementation_pairs": len(pairs), "projection_graph_nodes": len(empty.AllNodes()), "projection_graph_edges": len(empty.AllEdges())}
}
func rebuildControls(t *testing.T) map[string]any {
	a := rebuildRelation{Kind: graph.EdgeCalls, Source: "main.go::main", File: "main.go", Line: 4, Target: "main.go::A"}
	b := a
	b.Target = "main.go::B"
	result := map[string]any{}
	for _, tc := range []struct {
		name string
		h, c []rebuildRelation
		want rebuildCounts
	}{
		{"agree", []rebuildRelation{a}, []rebuildRelation{a}, rebuildCounts{Agree: 1}},
		{"different-target", []rebuildRelation{a}, []rebuildRelation{b}, rebuildCounts{DifferentTarget: 1}},
		{"heuristic-only", []rebuildRelation{a}, nil, rebuildCounts{HeuristicOnly: 1}},
		{"compiler-only", nil, []rebuildRelation{b}, rebuildCounts{CompilerOnly: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := rebuildCompare(tc.h, tc.c)
			require.Equal(t, tc.want, got[graph.EdgeCalls])
			result[tc.name] = got[graph.EdgeCalls]
		})
	}
	t.Run("all-agree-no-mutation-and-duplicates", func(t *testing.T) {
		g := graph.New()
		g.AddBatch([]*graph.Node{{ID: a.Source, Name: "main", Kind: graph.KindFunction}, {ID: a.Target, Name: "A", Kind: graph.KindFunction}}, []*graph.Edge{{From: a.Source, To: a.Target, Kind: a.Kind, FilePath: a.File, Line: a.Line}})
		beforeNodes, beforeEdges := g.AllNodes(), g.AllEdges()
		h, c := []rebuildRelation{a, b}, []rebuildRelation{b, a}
		beforeH, _ := json.Marshal(h)
		beforeC, _ := json.Marshal(c)
		got, dups := rebuildCompare(h, c)
		require.Equal(t, rebuildCounts{Agree: 2}, got[graph.EdgeCalls])
		require.Zero(t, dups)
		afterH, _ := json.Marshal(h)
		afterC, _ := json.Marshal(c)
		require.Equal(t, beforeH, afterH)
		require.Equal(t, beforeC, afterC)
		require.ElementsMatch(t, beforeNodes, g.AllNodes())
		require.ElementsMatch(t, beforeEdges, g.AllEdges())
		got, dups = rebuildCompare([]rebuildRelation{a, a}, []rebuildRelation{a})
		require.Equal(t, 1, dups)
		require.Equal(t, rebuildCounts{Agree: 1}, got[graph.EdgeCalls])
		result["all-agree-no-mutation"] = true
		result["duplicate-identities"] = dups
	})
	t.Run("compiler-independent-of-heuristic-and-method-sets", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, "control.go")
		fset := token.NewFileSet()
		syntax, e := goparser.ParseFile(fset, file, `package control
func A() {}
func B() {}
func Caller() { A() }
type Good interface { Ping() }
type Bad interface { Ping(string) }
type T struct {}
func (*T) Ping() {}
`, 0)
		require.NoError(t, e)
		info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
		pkg, e := (&types.Config{}).Check("control", fset, []*ast.File{syntax}, info)
		require.NoError(t, e)
		raw := &packages.Package{PkgPath: "control", Types: pkg, TypesInfo: info, Syntax: []*ast.File{syntax}, GoFiles: []string{file}, CompiledGoFiles: []string{file}}
		facts, decls, _ := rebuildProject(t, compilerProgram{pkgs: []*packages.Package{raw}, fset: fset, packages: 1}, root)
		ids := map[string]string{}
		for _, d := range decls {
			ids[d.Name] = d.ID
		}
		require.Contains(t, facts, rebuildRelation{Kind: graph.EdgeCalls, Source: ids["Caller"], File: "control.go", Line: 4, Target: ids["A"]})
		require.Contains(t, facts, rebuildRelation{Kind: graph.EdgeImplements, Source: ids["T"], File: "control.go", Line: 7, Target: ids["Good"]})
		require.NotContains(t, facts, rebuildRelation{Kind: graph.EdgeImplements, Source: ids["T"], File: "control.go", Line: 7, Target: ids["Bad"]})
		counts, _ := rebuildCompare(nil, facts)
		require.Positive(t, counts[graph.EdgeCalls].CompilerOnly)
		result["compiler-independent-of-heuristic"] = true
		result["types.Implements-positive-and-negative"] = true
	})
	t.Run("external-alias-unique-or-rejected", func(t *testing.T) {
		a := rebuildRelation{Target: "ext::go:fmt::Println", Aliases: []string{"stdlib::fmt::Println", ""}}
		aliases, ambiguous := rebuildExternalAliases([]rebuildRelation{a, a})
		require.Equal(t, "ext::go:fmt::Println", aliases["stdlib::fmt::Println"])
		// An edge the provider writes to the compiler's own external node
		// names the same target as the fact.
		require.Equal(t, "ext::go:fmt::Println", aliases["ext::go:fmt::Println"])
		require.NotContains(t, aliases, "")
		require.Empty(t, ambiguous)
		b := a
		b.Target = "different-package::Println"
		aliases, ambiguous = rebuildExternalAliases([]rebuildRelation{a, b})
		require.NotContains(t, aliases, "stdlib::fmt::Println")
		require.True(t, ambiguous["stdlib::fmt::Println"])
		require.Equal(t, "different-package::Println", aliases["different-package::Println"])
		result["external-alias-unique-or-rejected"] = true
	})
	t.Run("file-class-precedence", func(t *testing.T) {
		require.Equal(t, "testdata_fixtures", rebuildFileClass("a/testdata/b_test.go"))
		require.Equal(t, "testdata_fixtures", rebuildFileClass("a/fixtures/b.go"))
		require.Equal(t, "test_go", rebuildFileClass("a/b_test.go"))
		require.Equal(t, "non_test_go", rebuildFileClass("a/b.go"))
		require.Equal(t, "other_languages_config_docs", rebuildFileClass("a/README.md"))
		require.Equal(t, "no_file", rebuildFileClass(""))
		result["file-class-precedence"] = true
	})
	t.Run("assignment-node-maps-to-declaration", func(t *testing.T) {
		owner := &graph.Node{ID: "a.go::Run", Name: "Run", Kind: graph.KindFunction, FilePath: "a.go", Language: "go", StartLine: 10, EndLine: 30}
		local := func(name string, line int) *graph.Node {
			return &graph.Node{ID: fmt.Sprintf("a.go::Run#local:%s@+%d", name, line-9), Name: name, Kind: graph.KindLocal, FilePath: "a.go", Language: "go", StartLine: line, EndLine: line}
		}
		decl := func(name, kind string, line int) rebuildDeclaration {
			return rebuildDeclaration{ID: fmt.Sprintf("go:a.go:%d:2:%s", line, name), File: "a.go", Name: name, Kind: kind, Line: line, StartLine: line, EndLine: line}
		}
		decls := []rebuildDeclaration{
			decl("total", "local", 12), // the declaration node maps by line
			decl("p", "param", 10),     // a reassigned parameter
			decl("x", "local", 13),     // x and an inner shadow of it
			decl("x", "local", 16),
			decl("total", "local", 40), // outside the owner's lines
		}
		nodes := []*graph.Node{owner, local("total", 12), local("total", 14), local("p", 15), local("x", 18), local("total", 11)}
		mapping, loss, assignments := rebuildMapNodes(nodes, decls)
		require.Equal(t, "go:a.go:12:2:total", mapping["a.go::Run#local:total@+3"])
		require.Equal(t, "go:a.go:12:2:total", mapping["a.go::Run#local:total@+5"])
		require.Equal(t, "go:a.go:10:2:p", mapping["a.go::Run#local:p@+6"])
		require.NotContains(t, mapping, "a.go::Run#local:x@+9", "two preceding declarations: excluded")
		require.NotContains(t, mapping, "a.go::Run#local:total@+2", "no declaration at or before the line")
		require.Equal(t, map[string]int{"mapped": 2, "shadowed_excluded": 1}, assignments)
		require.Equal(t, 2, loss["unmapped_node:local"])
		result["assignment-node-maps-to-declaration"] = true
	})
	t.Run("function-value-reference-matches-calls-fact", func(t *testing.T) {
		declared := map[string]rebuildDeclaration{
			"go:p.go:3:6:F": {ID: "go:p.go:3:6:F", Kind: string(graph.KindFunction)},
			"go:p.go:5:2:v": {ID: "go:p.go:5:2:v", Kind: "local"},
		}
		rel := func(kind graph.EdgeKind, line int, target string) rebuildRelation {
			return rebuildRelation{Kind: kind, Source: "go:p.go:9:6:main", File: "p.go", Line: line, Target: target}
		}
		heuristic := []rebuildRelation{
			rel(graph.EdgeReferences, 10, "go:p.go:3:6:F"), // F passed as a value
			rel(graph.EdgeReferences, 11, "go:p.go:3:6:F"), // and called on the same line
			rel(graph.EdgeCalls, 11, "go:p.go:3:6:F"),
			rel(graph.EdgeReferences, 12, "go:p.go:3:6:F"), // compiler names another line
			rel(graph.EdgeReferences, 13, "go:p.go:5:2:v"), // not a function
		}
		compiler := []rebuildRelation{
			rel(graph.EdgeCalls, 10, "go:p.go:3:6:F"),
			rel(graph.EdgeCalls, 11, "go:p.go:3:6:F"),
			rel(graph.EdgeCalls, 14, "go:p.go:3:6:F"),
			rel(graph.EdgeCalls, 13, "go:p.go:5:2:v"),
		}
		require.Equal(t, 1, rebuildFuncValueReferences(heuristic, compiler, declared))
		require.Equal(t, rel(graph.EdgeReferences, 10, "go:p.go:3:6:F"), compiler[0])
		require.Equal(t, graph.EdgeCalls, compiler[1].Kind)
		require.Equal(t, graph.EdgeCalls, compiler[2].Kind)
		require.Equal(t, graph.EdgeCalls, compiler[3].Kind)
		result["function-value-reference-matches-calls-fact"] = true
	})
	t.Run("find-usages-kinds-match-query", func(t *testing.T) {
		// Given one edge of each copied usage kind, and of the kinds
		// find_usages leaves out, into one symbol.
		excluded := []graph.EdgeKind{graph.EdgeArgOf, graph.EdgeValueFlow, graph.EdgeAccessesField, graph.EdgeMemberOf}
		kinds := append([]graph.EdgeKind(nil), excluded...)
		for kind := range rebuildUsageKinds {
			kinds = append(kinds, kind)
		}
		target := &graph.Node{ID: "p.go::T", Name: "T", Kind: graph.KindType, FilePath: "p.go", Language: "go"}
		nodes, edges := []*graph.Node{target}, []*graph.Edge{}
		for i, kind := range kinds {
			caller := &graph.Node{ID: "p.go::caller_" + string(kind), Name: "caller_" + string(kind), Kind: graph.KindFunction, FilePath: "p.go", Language: "go"}
			nodes = append(nodes, caller)
			edges = append(edges, &graph.Edge{From: caller.ID, To: target.ID, Kind: kind, FilePath: "p.go", Line: i + 1})
		}
		g := graph.New()
		g.AddBatch(nodes, edges)
		// When find_usages answers for the symbol.
		got := map[graph.EdgeKind]bool{}
		for _, e := range query.NewEngine(g).FindUsages(target.ID).Edges {
			got[e.Kind] = true
		}
		// Then it returns exactly the copied kinds.
		for _, kind := range kinds {
			require.Equal(t, rebuildUsageKinds[kind], got[kind], "find_usages and rebuildUsageKinds disagree on %s", kind)
		}
		result["find-usages-kinds-match-query"] = len(rebuildUsageKinds)
	})
	t.Run("usage-view-counts-every-usage-kind-both-ways", func(t *testing.T) {
		// Given a function that reads field F (the graph names field G),
		// writes local x (right), and carries arg_of and accesses_field
		// edges, which find_usages leaves out.
		decl := func(name, kind string, line, end int) rebuildDeclaration {
			return rebuildDeclaration{ID: fmt.Sprintf("go:a.go:%d:2:%s", line, name), File: "a.go", Name: name, Kind: kind, Line: line, StartLine: line, EndLine: end}
		}
		caller, f, g, x := decl("Caller", "function", 3, 10), decl("F", "field", 12, 12), decl("G", "field", 13, 13), decl("x", "local", 4, 4)
		typ, iface := decl("S", "type", 11, 11), decl("I", "interface", 14, 14)
		node := func(id string, d rebuildDeclaration, kind graph.NodeKind) *graph.Node {
			return &graph.Node{ID: id, Name: d.Name, Kind: kind, FilePath: "a.go", Language: "go", StartLine: d.StartLine, EndLine: d.EndLine}
		}
		nodes := []*graph.Node{node("a.go::Caller", caller, graph.KindFunction), node("a.go::S.F", f, graph.KindField), node("a.go::S.G", g, graph.KindField), node("a.go::Caller::x", x, graph.KindLocal), node("a.go::S", typ, graph.KindType), node("a.go::I", iface, graph.KindInterface)}
		edge := func(kind graph.EdgeKind, to string, line int) *graph.Edge {
			return &graph.Edge{From: "a.go::Caller", To: to, Kind: kind, FilePath: "a.go", Line: line}
		}
		edges := []*graph.Edge{edge(graph.EdgeReads, "a.go::S.G", 5), edge(graph.EdgeWrites, "a.go::Caller::x", 6), edge(graph.EdgeAccessesField, "a.go::S.F", 5), edge(graph.EdgeArgOf, "a.go::Caller::x", 7), {From: "a.go::S", To: "a.go::I", Kind: graph.EdgeImplements, FilePath: "a.go", Line: 11}}
		fact := func(target string, line int) rebuildRelation {
			return rebuildRelation{Kind: graph.EdgeReferences, Source: caller.ID, File: "a.go", Line: line, Target: target}
		}
		compiler := []rebuildRelation{fact(f.ID, 5), fact(x.ID, 6), {Kind: graph.EdgeImplements, Source: typ.ID, File: "a.go", Line: 11, Target: iface.ID}}
		// When the find_usages view of those edges is classified.
		view := rebuildUsageEdges(edges)
		got := rebuildClassify(t, "usage-control", t.TempDir(), nodes, view, []rebuildDeclaration{caller, f, g, x, typ, iface}, map[string]bool{"a.go": true}, compiler)
		// Then the wrong read counts against precision and the right
		// write toward recall, each in its target group, implements still
		// agrees as implements, the excluded kinds count nowhere, and the
		// input edges keep their kinds.
		require.Equal(t, rebuildCounts{Agree: 1, DifferentTarget: 1}, got["counts"].(map[graph.EdgeKind]rebuildCounts)[graph.EdgeReferences])
		require.Equal(t, rebuildCounts{Agree: 1}, got["counts"].(map[graph.EdgeKind]rebuildCounts)[graph.EdgeImplements])
		require.Equal(t, map[string]rebuildRate{
			"package_level": rebuildRateOf(rebuildCounts{DifferentTarget: 1}),
			"local_param":   rebuildRateOf(rebuildCounts{Agree: 1}),
		}, got["references_split"])
		require.Equal(t, []graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites, graph.EdgeAccessesField, graph.EdgeArgOf, graph.EdgeImplements}, []graph.EdgeKind{edges[0].Kind, edges[1].Kind, edges[2].Kind, edges[3].Kind, edges[4].Kind})
		result["usage-view-counts-every-usage-kind-both-ways"] = true
	})
	t.Run("reference-split-by-target-group", func(t *testing.T) {
		// Given references at three sites into fields, locals, params,
		// an external symbol and an unknown target.
		declared := map[string]rebuildDeclaration{"F": {ID: "F", Kind: "field"}, "G": {ID: "G", Kind: "field"}, "L": {ID: "L", Kind: "local"}, "P": {ID: "P", Kind: "param"}}
		rel := func(line int, target string) rebuildRelation {
			return rebuildRelation{Kind: graph.EdgeReferences, Source: "S", File: "a.go", Line: line, Target: target}
		}
		h := []rebuildRelation{rel(1, "F"), rel(1, "L"), rel(1, "unknown::y"), rel(2, "ext::go:fmt::X")}
		c := []rebuildRelation{rel(1, "G"), rel(1, "L"), rel(3, "P")}
		// When each group is compared on its own.
		got := rebuildReferenceSplit(h, c, declared)
		// Then a field miss is a different target, an extra external is
		// heuristic-only, a missed param is compiler-only, and the
		// unknown target counts in neither group.
		require.Equal(t, map[string]rebuildRate{
			"package_level": rebuildRateOf(rebuildCounts{DifferentTarget: 1, HeuristicOnly: 1}),
			"local_param":   rebuildRateOf(rebuildCounts{Agree: 1, CompilerOnly: 1}),
		}, got)
		require.Equal(t, 1.0, got["local_param"].Precision)
		require.Equal(t, 0.5, got["local_param"].Recall)
		result["reference-split-by-target-group"] = true
	})
	t.Run("heap-peak-sees-held-allocation", func(t *testing.T) {
		// Given work that holds about 64 MiB for 500ms.
		const held = 64 << 20
		work := func() error {
			b := make([]byte, held)
			for i := range b {
				b[i] = 1
			}
			time.Sleep(500 * time.Millisecond) // the sampler ticks every 200ms
			runtime.KeepAlive(b)
			return nil
		}
		// When its heap peak is sampled.
		peak, samples, e := rebuildHeapPeak(work)
		// Then the peak covers the held bytes and the sampler ran.
		require.NoError(t, e)
		require.GreaterOrEqual(t, peak, uint64(held))
		require.GreaterOrEqual(t, samples, 1)
		result["heap-peak-sees-held-allocation"] = true
	})
	t.Run("largest-packages-rank", func(t *testing.T) {
		// Given package a whose test variant repeats x.go, and packages b
		// and c, where a and c tie once x.go counts once.
		pkgs := []rebuildCoveragePackage{
			{Path: "m/a", CompiledFiles: []string{"/r/a/x.go", "/r/a/y.go"}},
			{Path: "m/a", CompiledFiles: []string{"/r/a/x.go", "/r/a/x_test.go"}},
			{Path: "m/c", CompiledFiles: []string{"/r/c/w.go"}},
			{Path: "m/b", CompiledFiles: []string{"/r/b/z.go"}},
		}
		sizes := map[string]int64{"/r/a/x.go": 100, "/r/a/y.go": 50, "/r/a/x_test.go": 30, "/r/b/z.go": 200, "/r/c/w.go": 180}
		// When the two largest are chosen.
		got := rebuildLargestPackages(pkgs, sizes, 2)
		// Then b comes first and a wins the tie with c by path.
		require.Equal(t, []rebuildPackageSize{{Path: "m/b", Bytes: 200, Files: 1}, {Path: "m/a", Bytes: 180, Files: 3}}, got)
		result["largest-packages-rank"] = true
	})
	t.Run("largest-packages-without-tests", func(t *testing.T) {
		// Given package a whose test file and test main outweigh package b,
		// and a's test variant and external test package.
		pkgs := []rebuildCoveragePackage{
			{ID: "m/a", Path: "m/a", CompiledFiles: []string{"/r/a/a.go"}},
			{ID: "m/a [m/a.test]", Path: "m/a", CompiledFiles: []string{"/r/a/a.go", "/r/a/a_test.go"}},
			{ID: "m/a_test [m/a.test]", Path: "m/a_test", CompiledFiles: []string{"/r/a/ext_test.go"}},
			{ID: "m/a.test", Path: "m/a.test", CompiledFiles: []string{"/cache/a.test/testmain.go"}},
			{ID: "m/b", Path: "m/b", CompiledFiles: []string{"/r/b/b.go"}},
		}
		sizes := map[string]int64{"/r/a/a.go": 100, "/r/a/a_test.go": 300, "/r/a/ext_test.go": 50, "/cache/a.test/testmain.go": 500, "/r/b/b.go": 200}
		// When the provider loads tests, a's test file leads the ranking
		// and the test main is never ranked.
		scoped, e := rebuildCoverageScope(pkgs, true)
		require.NoError(t, e)
		require.Equal(t, []rebuildPackageSize{{Path: "m/a", Bytes: 400, Files: 2}, {Path: "m/b", Bytes: 200, Files: 1}, {Path: "m/a_test", Bytes: 50, Files: 1}}, rebuildLargestPackages(scoped, sizes, 5))
		// Then without tests, b leads, a counts only a.go, and no test
		// package is ranked.
		scoped, e = rebuildCoverageScope(pkgs, false)
		require.NoError(t, e)
		require.Equal(t, []rebuildPackageSize{{Path: "m/b", Bytes: 200, Files: 1}, {Path: "m/a", Bytes: 100, Files: 1}}, rebuildLargestPackages(scoped, sizes, 5))
		require.Len(t, pkgs, 5, "the input is not changed")
		result["largest-packages-without-tests"] = true
	})
	t.Run("coverage-without-id-refused-without-tests", func(t *testing.T) {
		// Given an older coverage entry without an id.
		pkgs := []rebuildCoveragePackage{{Path: "m/a", CompiledFiles: []string{"/r/a/a.go", "/r/a/a_test.go"}}}
		// Then tests off refuses it, and tests on keeps it.
		_, e := rebuildCoverageScope(pkgs, false)
		require.ErrorContains(t, e, "coverage package m/a has no id")
		scoped, e := rebuildCoverageScope(pkgs, true)
		require.NoError(t, e)
		require.Equal(t, pkgs, scoped)
		result["coverage-without-id-refused-without-tests"] = true
	})
	t.Run("recipe-names-its-corpus", func(t *testing.T) {
		// Given a Gortex-shaped corpus (it holds the harness file) and another one.
		gortexRoot, otherRoot := t.TempDir(), t.TempDir()
		harness := filepath.Join(gortexRoot, filepath.FromSlash(rebuildHarness))
		require.NoError(t, os.MkdirAll(filepath.Dir(harness), 0o755))
		require.NoError(t, os.WriteFile(harness, []byte("package goanalysis\n"), 0o644))
		// Then a recipe needs its commit, a Gortex recipe must name the
		// harness file, a named harness file must exist, and another corpus
		// runs without one.
		require.ErrorContains(t, rebuildCheckRecipe(rebuildOptions{Root: otherRoot}), "InputCommit")
		require.ErrorContains(t, rebuildCheckRecipe(rebuildOptions{Root: gortexRoot, InputCommit: "c"}), "must name it as Harness")
		require.NoError(t, rebuildCheckRecipe(rebuildOptions{Root: gortexRoot, InputCommit: "c", Harness: rebuildHarness}))
		require.ErrorContains(t, rebuildCheckRecipe(rebuildOptions{Root: otherRoot, InputCommit: "c", Harness: rebuildHarness}), "recipe Harness")
		require.NoError(t, rebuildCheckRecipe(rebuildOptions{Root: otherRoot, InputCommit: "c"}))
		result["recipe-names-its-corpus"] = true
	})
	t.Run("non-gortex-recipe-classifies-without-overlay", func(t *testing.T) {
		// Given a tiny module that is not Gortex and a recipe without Harness.
		root := t.TempDir()
		writeGoMod(t, root, "example.com/tiny")
		writeFile(t, root, "tiny.go", "package tiny\n\nfunc A() {}\n\nfunc Caller() { A() }\n")
		opts := rebuildOptions{Root: root, InputCommit: "tiny"}
		require.NoError(t, rebuildCheckRecipe(opts))
		// When the compiler side loads through the harness loader.
		var overlays []map[string][]byte
		load := rebuildPackagesLoad(opts)
		provider := NewProvider(ModeTypeCheck, rebuildProviderTests(opts), zap.NewNop())
		t.Cleanup(func() { require.NoError(t, provider.Close()) })
		provider.packagesLoad = func(c *packages.Config, patterns ...string) ([]*packages.Package, error) {
			pkgs, err := load(c, patterns...)
			overlays = append(overlays, c.Overlay)
			return pkgs, err
		}
		program, e := provider.loadCompilerProgram(context.Background(), root, nil, "./...")
		require.NoError(t, e)
		facts, decls, _ := rebuildProject(t, program, root)
		// Then no overlay is installed, the native index excludes only the
		// built-ins, and the classify path compares the call.
		require.NotEmpty(t, overlays)
		for _, overlay := range overlays {
			require.Empty(t, overlay)
		}
		require.Equal(t, excludes.Builtin, rebuildIndexExcludes(opts.Harness))
		require.Equal(t, append(append([]string(nil), excludes.Builtin...), rebuildHarness), rebuildIndexExcludes(rebuildHarness))
		gortexConfig := &packages.Config{Dir: root}
		_, _ = rebuildPackagesLoad(rebuildOptions{Root: root, Harness: rebuildHarness})(gortexConfig, "./...")
		require.Contains(t, gortexConfig.Overlay, filepath.Join(root, filepath.FromSlash(rebuildHarness)), "a Gortex recipe keeps the overlay")
		store := graph.New()
		reg := parser.NewRegistry()
		languages.RegisterAll(reg)
		cfg := config.Default().Index
		cfg.Exclude = rebuildIndexExcludes(opts.Harness)
		idx := indexer.New(store, reg, cfg, zap.NewNop())
		idx.SetRootPath(root)
		_, e = idx.IndexCtx(context.Background(), root)
		require.NoError(t, e)
		covered := map[string]bool{"tiny.go": true}
		got := rebuildClassify(t, "tiny", t.TempDir(), store.AllNodes(), store.AllEdges(), decls, covered, facts)
		require.Equal(t, rebuildCounts{Agree: 1}, got["counts"].(map[graph.EdgeKind]rebuildCounts)[graph.EdgeCalls])
		result["non-gortex-recipe-classifies-without-overlay"] = true
	})
	t.Run("provider-tests-recipe", func(t *testing.T) {
		// Given recipes without ProviderTests, with it on and with it off.
		on, off := true, false
		// Then absent means today's includeTest=true, and provider.json's
		// fidelity lines name the recipe values.
		require.True(t, rebuildProviderTests(rebuildOptions{}))
		require.True(t, rebuildProviderTests(rebuildOptions{ProviderTests: &on}))
		require.False(t, rebuildProviderTests(rebuildOptions{ProviderTests: &off}))
		require.Contains(t, rebuildTestsFidelity(true), "includeTest=true")
		require.Contains(t, rebuildTestsFidelity(false), "includeTest=false")
		require.Contains(t, rebuildBuildFidelity(rebuildOptions{}), "no harness overlay")
		require.Contains(t, rebuildBuildFidelity(rebuildOptions{Harness: rebuildHarness}), "harness file overlaid")
		require.Contains(t, rebuildBuildFidelity(rebuildOptions{BuildTags: []string{"x", "y"}, GOOS: "linux", CGOEnabled: "0"}), "-tags=x,y, GOOS=linux, CGO_ENABLED=0")
		result["provider-tests-recipe"] = true
	})
	t.Run("provider-scope-without-tests", func(t *testing.T) {
		// Given covered files and facts in a source file and a test file.
		covered := map[string]bool{"a.go": true, "a_test.go": true}
		facts := []rebuildRelation{{Kind: graph.EdgeCalls, File: "a.go"}, {Kind: graph.EdgeCalls, File: "a_test.go"}}
		// When the provider phase runs with tests on and with tests off.
		sameCovered, sameFacts := rebuildProviderScope(covered, facts, true)
		scopedCovered, scopedFacts := rebuildProviderScope(covered, facts, false)
		// Then tests on keeps both, tests off drops the test file from both
		// sides, and the inputs are unchanged.
		require.Equal(t, covered, sameCovered)
		require.Equal(t, facts, sameFacts)
		require.Equal(t, map[string]bool{"a.go": true}, scopedCovered)
		require.Equal(t, []rebuildRelation{{Kind: graph.EdgeCalls, File: "a.go"}}, scopedFacts)
		require.Len(t, covered, 2)
		require.Len(t, facts, 2)
		result["provider-scope-without-tests"] = true
	})
	t.Run("input-manifest-matches-corpus", func(t *testing.T) {
		// Given a corpus with a listed file, an unlisted .go file, the
		// harness file and an unlisted non-Go file, and a manifest of the
		// listed file.
		root := t.TempDir()
		writeFile(t, root, "a.go", "package a\n")
		writeFile(t, root, "extra/b.go", "package b\n")
		writeFile(t, root, rebuildHarness, "package goanalysis\n")
		writeFile(t, root, "README.md", "x\n")
		sum := sha256.Sum256([]byte("package a\n"))
		manifest := filepath.Join(t.TempDir(), "manifest.json")
		write := func(files []rebuildManifestFile) {
			data, e := json.Marshal(files)
			require.NoError(t, e)
			require.NoError(t, os.WriteFile(manifest, data, 0o644))
		}
		write([]rebuildManifestFile{{Path: "a.go", Bytes: 10, SHA256: hex.EncodeToString(sum[:])}})
		// Then the corpus matches, and the unlisted .go file is reported.
		extra, e := rebuildCheckManifest(root, manifest, rebuildHarness)
		require.NoError(t, e)
		require.Equal(t, []string{"extra/b.go"}, extra)
		// And a changed file or a missing file fails the check.
		writeFile(t, root, "a.go", "package A\n")
		_, e = rebuildCheckManifest(root, manifest, rebuildHarness)
		require.ErrorContains(t, e, "input manifest file a.go")
		write([]rebuildManifestFile{{Path: "gone.go", Bytes: 1, SHA256: "00"}})
		_, e = rebuildCheckManifest(root, manifest, rebuildHarness)
		require.ErrorContains(t, e, "input manifest file gone.go")
		result["input-manifest-matches-corpus"] = true
	})
	t.Run("provider-probes-on-tiny-module", func(t *testing.T) {
		// Given a module where a imports b, bad does not type-check, and
		// tagged builds only with the tag special.
		root, e := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, e)
		writeGoMod(t, root, "example.com/probe")
		writeFile(t, root, "b/b.go", "package b\n\nfunc B() int { return 1 }\n")
		writeFile(t, root, "a/a.go", "package a\n\nimport \"example.com/probe/b\"\n\nfunc A() int { return b.B() }\n")
		writeFile(t, root, "bad/bad.go", "package bad\n\nfunc Bad() int { return \"x\" }\n\nfunc Caller() { Bad() }\n")
		writeFile(t, root, "tagged/tagged.go", "//go:build special\n\npackage tagged\n\nfunc T() {}\n\nfunc U() { T() }\n")
		index := func() graph.Store {
			store := graph.New()
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			idx := indexer.New(store, reg, config.Default().Index, zap.NewNop())
			idx.SetRootPath(root)
			_, e := idx.IndexCtx(context.Background(), root)
			require.NoError(t, e)
			return store
		}
		enrich := func(opts rebuildOptions, store graph.Store) []rebuildLoadedPackage {
			var loaded []rebuildLoadedPackage
			provider := NewProvider(ModeTypeCheck, false, zap.NewNop())
			t.Cleanup(func() { require.NoError(t, provider.Close()) })
			provider.packagesLoad = rebuildRecordLoads(rebuildPackagesLoad(opts), &loaded)
			_, e := provider.EnrichRepoContext(context.Background(), store, "", root, nil)
			require.NoError(t, e)
			return loaded
		}
		opts := rebuildOptions{Root: root, InputCommit: "probe"}
		store := index()
		nodes, edges := rebuildCopyGraph(store)
		loaded := enrich(opts, store)
		// Then the fallback counts name bad's file and the file the build
		// leaves out, with the heuristic call on it.
		fallback := rebuildFallback(store, root, "go-types", loaded)
		require.Equal(t, []string{"bad/bad.go"}, fallback["failed_package_files"])
		require.Equal(t, []string{"tagged/tagged.go"}, fallback["outside_loaded_files"])
		require.Positive(t, fallback["heuristic_edges_outside_loaded_files"].(map[graph.EdgeKind]int)[graph.EdgeCalls])
		// And the edit probe rechecks b with its importer a in one call.
		editor := NewProvider(ModeTypeCheck, false, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, editor.Close()) })
		editor.packagesLoad = rebuildPackagesLoad(opts)
		probe := rebuildEditProbe(t, editor, store, root, loaded)
		require.Contains(t, probe["importer_recheck"], "does not recheck importers")
		byPath := map[string]map[string]any{}
		for _, row := range probe["packages"].([]map[string]any) {
			byPath[row["path"].(string)] = row
		}
		require.Equal(t, "b/b.go", byPath["example.com/probe/b"]["edit_file"])
		require.Equal(t, 1, byPath["example.com/probe/b"]["importers"])
		require.Equal(t, 2, byPath["example.com/probe/b"]["with_importers"].(map[string]any)["files"])
		require.Equal(t, 0, byPath["example.com/probe/a"]["importers"])
		// And a second pass on the copy writes the same provider edges.
		first := rebuildProviderEdgeSet(store.AllEdges(), "go-types")
		require.NotEmpty(t, first)
		repeat := rebuildProviderRepeat(t, opts, nodes, edges, first)
		require.Equal(t, 0, repeat["only_first"])
		require.Equal(t, 0, repeat["only_second"])
		// And with the tag, tagged is loaded and leaves the fallback; GOOS
		// and CGO_ENABLED reach the go command's environment.
		tagged := rebuildOptions{Root: root, InputCommit: "probe", BuildTags: []string{"special"}, GOOS: runtime.GOOS, CGOEnabled: "0"}
		require.NoError(t, rebuildCheckRecipe(tagged))
		taggedStore := index()
		require.Empty(t, rebuildFallback(taggedStore, root, "go-types", enrich(tagged, taggedStore))["outside_loaded_files"])
		envConfig := &packages.Config{Dir: root, Mode: packages.NeedName}
		_, e = rebuildPackagesLoad(tagged)(envConfig, "./b")
		require.NoError(t, e)
		require.Contains(t, envConfig.Env, "GOOS="+runtime.GOOS)
		require.Contains(t, envConfig.Env, "CGO_ENABLED=0")
		require.ErrorContains(t, rebuildCheckRecipe(rebuildOptions{Root: root, InputCommit: "probe", CGOEnabled: "yes"}), "CGOEnabled")
		result["provider-probes-on-tiny-module"] = true
	})
	t.Run("provider-edge-sets-compare", func(t *testing.T) {
		// Given provider and heuristic edges, and a copy of a graph.
		edges := []*graph.Edge{
			{From: "a", To: "b", Kind: graph.EdgeCalls, Line: 2, Meta: map[string]any{"semantic_source": "go-types"}},
			{From: "a", To: "c", Kind: graph.EdgeCalls, Line: 1, Meta: map[string]any{"semantic_source": "go-types"}},
			{From: "a", To: "d", Kind: graph.EdgeCalls, Line: 1},
		}
		// Then the set holds only provider rows, sorted, and a comparison
		// counts each side's extra rows.
		first := rebuildProviderEdgeSet(edges, "go-types")
		require.Equal(t, []string{"a\tb\tcalls\t2", "a\tc\tcalls\t1"}, first)
		got := rebuildCompareEdgeSets(first, []string{"a\tc\tcalls\t1", "a\tc\tcalls\t1", "a\te\tcalls\t3"})
		require.Equal(t, 1, got["only_first"])
		require.Equal(t, 2, got["only_second"])
		require.Equal(t, []string{"a\tb\tcalls\t2"}, got["only_first_examples"])
		require.Equal(t, []string{"a\tc\tcalls\t1", "a\te\tcalls\t3"}, got["only_second_examples"])
		// And a change to a copied edge's Meta leaves the original unchanged.
		store := graph.New()
		store.AddBatch([]*graph.Node{{ID: "a", Kind: graph.KindFunction, Name: "a", FilePath: "a.go"}, {ID: "b", Kind: graph.KindFunction, Name: "b", FilePath: "a.go"}}, []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1, Meta: map[string]any{"k": "v"}}})
		_, copied := rebuildCopyGraph(store)
		require.Len(t, copied, 1)
		copied[0].Meta["k"] = "changed"
		require.Equal(t, "v", store.AllEdges()[0].Meta["k"])
		result["provider-edge-sets-compare"] = true
	})
	t.Run("saved-oracle-build-matches-recipe", func(t *testing.T) {
		// Given a saved oracle built with tags x and GOOS linux, and an older
		// one whose recipe has no build fields.
		tagged, older := t.TempDir(), t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tagged, "execution.json"), []byte(`{"recipe":{"BuildTags":["x"],"GOOS":"linux"}}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(older, "execution.json"), []byte(`{"recipe":{"InputCommit":"c"}}`), 0o644))
		// Then the same settings pass, and a different tag, GOOS or
		// CGO_ENABLED is refused.
		require.NoError(t, rebuildCheckSavedBuild(rebuildOptions{SavedOracle: tagged, BuildTags: []string{"x"}, GOOS: "linux"}))
		require.ErrorContains(t, rebuildCheckSavedBuild(rebuildOptions{SavedOracle: tagged, BuildTags: []string{"y"}, GOOS: "linux"}), "was built with tags [x]")
		require.ErrorContains(t, rebuildCheckSavedBuild(rebuildOptions{SavedOracle: tagged, BuildTags: []string{"x"}}), "GOOS")
		require.ErrorContains(t, rebuildCheckSavedBuild(rebuildOptions{SavedOracle: tagged, BuildTags: []string{"x"}, GOOS: "linux", CGOEnabled: "0"}), "CGO_ENABLED")
		// And an older oracle matches the defaults only, and a missing
		// execution.json is refused.
		require.NoError(t, rebuildCheckSavedBuild(rebuildOptions{SavedOracle: older}))
		require.Error(t, rebuildCheckSavedBuild(rebuildOptions{SavedOracle: older, CGOEnabled: "0"}))
		require.ErrorContains(t, rebuildCheckSavedBuild(rebuildOptions{SavedOracle: t.TempDir()}), "saved oracle recipe")
		result["saved-oracle-build-matches-recipe"] = true
	})
	t.Run("record-loads-concurrent-appends", func(t *testing.T) {
		// Given a loader that returns 100 packages, called from 32
		// goroutines at once.
		pkgs := make([]*packages.Package, 100)
		for i := range pkgs {
			pkgs[i] = &packages.Package{ID: fmt.Sprint(i)}
		}
		var loaded []rebuildLoadedPackage
		record := rebuildRecordLoads(func(*packages.Config, ...string) ([]*packages.Package, error) { return pkgs, nil }, &loaded)
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() { _, _ = record(&packages.Config{Mode: packages.NeedTypes}) })
		}
		wg.Wait()
		// Then no record is lost.
		require.Len(t, loaded, 3200)
		result["record-loads-concurrent-appends"] = true
	})
	return result
}

// TestRebuildAccuracyControls runs the harness controls on their small
// fixtures, without the corpus.
func TestRebuildAccuracyControls(t *testing.T) {
	rebuildControls(t)
	t.Run("index-only", func(t *testing.T) {
		// Given a TypeScript corpus, with no go.mod, and an IndexOnly recipe.
		root, out := t.TempDir(), t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "a.ts"), []byte("export function callee() {}\nexport function caller() { callee() }\n"), 0o644))
		opts := rebuildOptions{Root: root, Out: out, InputCommit: "c", IndexOnly: true}
		require.NoError(t, rebuildCheckRecipe(opts))
		// When it runs.
		rebuildIndexOnlyRun(t, opts)
		// Then the graph files hold the functions and the call, and
		// execution.json the recipe.
		var callee string
		for _, n := range rebuildReadJSONL[graph.Node](t, filepath.Join(out, "gortex-nodes.jsonl")) {
			if n.Kind == graph.KindFunction && n.Name == "callee" && n.FilePath == "a.ts" {
				callee = n.ID
			}
		}
		require.NotEmpty(t, callee)
		calls := 0
		for _, e := range rebuildReadJSONL[graph.Edge](t, filepath.Join(out, "gortex-edges.jsonl")) {
			if e.Kind == graph.EdgeCalls && e.To == callee {
				calls++
			}
		}
		require.Equal(t, 1, calls)
		var execution struct {
			Recipe      rebuildOptions `json:"recipe"`
			InputCommit string         `json:"input_commit"`
			ElapsedNS   int64          `json:"elapsed_ns"`
		}
		data, err := os.ReadFile(filepath.Join(out, "execution.json"))
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &execution))
		require.Equal(t, []any{opts, "c", true}, []any{execution.Recipe, execution.InputCommit, execution.ElapsedNS > 0})
		// And IndexOnly refuses the compiler-side fields.
		for _, bad := range []rebuildOptions{{Provider: true}, {SavedOracle: out}, {SavedGraph: out}, {CodeGraph: out}} {
			bad.InputCommit, bad.IndexOnly = "c", true
			require.ErrorContains(t, rebuildCheckRecipe(bad), "IndexOnly takes no", bad)
		}
	})
}

func rebuildNodeKind(k string) string {
	switch k {
	case "struct", "type_alias":
		return "type"
	case "enum_member":
		// An iota-block constant is a KindEnumMember node; the compiler
		// declares it a constant.
		return "constant"
	default:
		return k
	}
}

// rebuildSavedReceiverKinds gives a receiver declaration from a saved oracle
// the kind the fresh path gives it (rebuildCompilerDeclarations: param). An
// oracle saved before that rule stored receivers as variable, which a
// package-level variable also is, and with no owner, so the saved data cannot
// tell the two apart. It parses each declaring file under root and turns a
// variable declaration into a param where its name and position are a name in
// a FuncDecl receiver list. It reads only the corpus source, never the graph,
// so every head gets the same declarations. It returns how many it changed.
func rebuildSavedReceiverKinds(root string, decls []rebuildDeclaration) (int, error) {
	byFile := map[string][]int{}
	for i, d := range decls {
		if d.Kind == string(graph.KindVariable) {
			byFile[d.File] = append(byFile[d.File], i)
		}
	}
	changed := 0
	for _, file := range slices.Sorted(maps.Keys(byFile)) {
		fset := token.NewFileSet()
		parsed, err := goparser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(file)), nil, goparser.SkipObjectResolution)
		if err != nil {
			return changed, fmt.Errorf("parse %s for receiver declarations: %w", file, err)
		}
		receivers := map[string]bool{}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil {
				continue
			}
			for _, field := range fn.Recv.List {
				for _, name := range field.Names {
					pos := fset.Position(name.Pos())
					receivers[fmt.Sprintf("%s:%d:%d", name.Name, pos.Line, pos.Column)] = true
				}
			}
		}
		for _, i := range byFile[file] {
			if receivers[fmt.Sprintf("%s:%d:%d", decls[i].Name, decls[i].Line, decls[i].Column)] {
				decls[i].Kind = string(graph.KindParam)
				changed++
			}
		}
	}
	return changed, nil
}

// rebuildSavedResultKinds gives a named-result declaration from a saved
// oracle the kind the fresh path gives it (rebuildCompilerDeclarations:
// param, since the definition matcher maps a named result to its result
// node). An oracle saved before that rule stored named results as variable
// with no owner. It parses each declaring file under root and turns a
// variable declaration into a param where its name and position are a name
// in a FuncDecl's result list, or in the result list of a function literal
// directly in a FuncDecl body. A nested literal's results stay variable, as
// the fresh path leaves them. It reads only the corpus source, never the
// graph, so every head gets the same declarations. It returns how many it
// changed.
func rebuildSavedResultKinds(root string, decls []rebuildDeclaration) (int, error) {
	byFile := map[string][]int{}
	for i, d := range decls {
		if d.Kind == string(graph.KindVariable) {
			byFile[d.File] = append(byFile[d.File], i)
		}
	}
	changed := 0
	for _, file := range slices.Sorted(maps.Keys(byFile)) {
		fset := token.NewFileSet()
		parsed, err := goparser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(file)), nil, goparser.SkipObjectResolution)
		if err != nil {
			return changed, fmt.Errorf("parse %s for named results: %w", file, err)
		}
		results := map[string]bool{}
		mark := func(list *ast.FieldList) {
			if list == nil {
				return
			}
			for _, field := range list.List {
				for _, name := range field.Names {
					pos := fset.Position(name.Pos())
					results[fmt.Sprintf("%s:%d:%d", name.Name, pos.Line, pos.Column)] = true
				}
			}
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			mark(fn.Type.Results)
			if fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if lit, ok := n.(*ast.FuncLit); ok {
					mark(lit.Type.Results)
					return false
				}
				return true
			})
		}
		for _, i := range byFile[file] {
			if results[fmt.Sprintf("%s:%d:%d", decls[i].Name, decls[i].Line, decls[i].Column)] {
				decls[i].Kind = string(graph.KindParam)
				changed++
			}
		}
	}
	return changed, nil
}

func rebuildMapNodes(nodes []*graph.Node, decls []rebuildDeclaration) (map[string]string, map[string]int, map[string]int) {
	byName := map[string][]rebuildDeclaration{}
	for _, d := range decls {
		key := d.File + "\x00" + d.Name
		byName[key] = append(byName[key], d)
	}
	byID := make(map[string]*graph.Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	out := map[string]string{}
	loss := map[string]int{}
	assignments := map[string]int{}
	for _, n := range nodes {
		if n.Language != "go" && !strings.HasSuffix(n.FilePath, ".go") {
			continue
		}
		candidates := map[string]rebuildDeclaration{}
		kind := rebuildNodeKind(string(n.Kind))
		end := max(n.StartLine, n.EndLine)
		for _, d := range byName[n.FilePath+"\x00"+n.Name] {
			compatible := kind == d.Kind || kind == "variable" && (d.Kind == "local" || d.Kind == "param" || d.Kind == "field")
			if !compatible || d.Line < n.StartLine || d.Line > end {
				continue
			}
			candidates[d.ID] = d
		}
		if len(candidates) > 1 {
			exact := map[string]rebuildDeclaration{}
			for id, d := range candidates {
				if d.Line == n.StartLine {
					exact[id] = d
				}
			}
			if len(exact) == 1 {
				candidates = exact
			}
		}
		if len(candidates) == 0 && n.Kind == graph.KindLocal {
			if id, outcome := rebuildAssignmentDecl(n, byID, byName[n.FilePath+"\x00"+n.Name]); outcome != "" {
				assignments[outcome]++
				if id != "" {
					out[n.ID] = id
					continue
				}
			}
		}
		if len(candidates) == 1 {
			for id := range candidates {
				out[n.ID] = id
			}
		} else if len(candidates) == 0 {
			loss["unmapped_node:"+string(n.Kind)]++
		} else {
			loss["ambiguous_node:"+string(n.Kind)]++
		}
	}
	return out, loss, assignments
}

// rebuildAssignmentDecl maps a dataflow assignment node
// `<owner>#local:x@+N` to the compiler declaration of the variable it
// assigns: the local or parameter x declared in the same file within the
// owner function's lines, at or before the assignment line. The compiler
// records a use of x after `x = v` against that declaration. When more
// than one such declaration precedes the line (possible shadowing) the node
// stays unmapped; outcome counts both cases ("mapped",
// "shadowed_excluded") and is "" for a node that is not an assignment node
// or has no candidate.
func rebuildAssignmentDecl(n *graph.Node, byID map[string]*graph.Node, sameName []rebuildDeclaration) (id, outcome string) {
	i := strings.Index(n.ID, "#local:")
	if i <= 0 {
		return "", ""
	}
	owner := byID[n.ID[:i]]
	if owner == nil {
		return "", ""
	}
	var found []rebuildDeclaration
	for _, d := range sameName {
		if (d.Kind == "local" || d.Kind == "param") && d.Line >= owner.StartLine && d.Line <= max(owner.StartLine, owner.EndLine) && d.Line <= n.StartLine {
			found = append(found, d)
		}
	}
	switch len(found) {
	case 0:
		return "", ""
	case 1:
		return found[0].ID, "mapped"
	default:
		return "", "shadowed_excluded"
	}
}
func rebuildFileClass(path string) string {
	if path == "" {
		return "no_file"
	}
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == "testdata" || part == "fixtures" || part == "fixture" {
			return "testdata_fixtures"
		}
	}
	if strings.HasSuffix(path, "_test.go") {
		return "test_go"
	}
	if strings.HasSuffix(path, ".go") {
		return "non_test_go"
	}
	return "other_languages_config_docs"
}
func rebuildInventory(nodes []*graph.Node, edges []*graph.Edge) map[string]any {
	nodeKinds, edgeKinds := map[string]int{}, map[string]int{}
	nodeClass, edgeClass, endpointClass := map[string]map[string]int{}, map[string]map[string]int{}, map[string]map[string]int{}
	byID := map[string]*graph.Node{}
	add := func(m map[string]map[string]int, outer, kind string) {
		if m[outer] == nil {
			m[outer] = map[string]int{}
		}
		m[outer][kind]++
	}
	goNodes, goEdges, bothGo := 0, 0, 0
	for _, n := range nodes {
		byID[n.ID] = n
		nodeKinds[string(n.Kind)]++
		add(nodeClass, rebuildFileClass(n.FilePath), string(n.Kind))
		if n.Language == "go" || strings.HasSuffix(n.FilePath, ".go") {
			goNodes++
		}
	}
	for _, e := range edges {
		edgeKinds[string(e.Kind)]++
		source, target := byID[e.From], byID[e.To]
		sf, tf := "", ""
		if source != nil {
			sf = source.FilePath
		}
		if target != nil {
			tf = target.FilePath
		}
		add(edgeClass, rebuildFileClass(sf), string(e.Kind))
		add(endpointClass, rebuildFileClass(sf)+" -> "+rebuildFileClass(tf), string(e.Kind))
		if source != nil && (source.Language == "go" || strings.HasSuffix(source.FilePath, ".go")) {
			goEdges++
			if target != nil && (target.Language == "go" || strings.HasSuffix(target.FilePath, ".go")) {
				bothGo++
			}
		}
	}
	return map[string]any{"nodes": len(nodes), "edges": len(edges), "node_kinds": nodeKinds, "edge_kinds": edgeKinds, "nodes_by_file_class_kind": nodeClass, "edges_by_source_endpoint_file_class_kind": edgeClass, "edges_by_endpoint_class_kind": endpointClass, "go_nodes": goNodes, "go_source_edges": goEdges, "both_go_endpoint_edges": bothGo}
}

// rebuildExternalAliases maps each resolver stub name of an external
// compiler target to that target when the name is unique, and each external
// target to itself, so an edge the provider wrote to the compiler's own
// external node names the same target as the fact.
func rebuildExternalAliases(facts []rebuildRelation) (map[string]string, map[string]bool) {
	targets := map[string]map[string]bool{}
	self := map[string]bool{}
	for _, r := range facts {
		if len(r.Aliases) > 0 {
			self[r.Target] = true
		}
		for _, alias := range r.Aliases {
			if alias == "" {
				continue
			}
			if targets[alias] == nil {
				targets[alias] = map[string]bool{}
			}
			targets[alias][r.Target] = true
		}
	}
	aliases, ambiguous := map[string]string{}, map[string]bool{}
	for alias, ids := range targets {
		if len(ids) != 1 {
			ambiguous[alias] = true
			continue
		}
		for id := range ids {
			aliases[alias] = id
		}
	}
	for target := range self {
		aliases[target] = target
	}
	return aliases, ambiguous
}

func rebuildClassify(t *testing.T, name, out string, nodes []*graph.Node, edges []*graph.Edge, decls []rebuildDeclaration, covered map[string]bool, savedCompiler []rebuildRelation) map[string]any {
	t.Helper()
	mapping, nodeLoss, assignmentNodes := rebuildMapNodes(nodes, decls)
	byID := map[string]*graph.Node{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	declared := map[string]rebuildDeclaration{}
	for _, d := range decls {
		declared[d.ID] = d
	}
	compiler := []rebuildRelation{}
	compilerExcluded := map[graph.EdgeKind]int{}
	aliases, ambiguousAliases := rebuildExternalAliases(savedCompiler)
	for _, r := range savedCompiler {
		if rebuildSupported(r.Kind) && declared[r.Source].Line > 0 && r.Target != "" {
			compiler = append(compiler, r)
		} else {
			compilerExcluded[r.Kind]++
		}
	}
	heuristic := []rebuildRelation{}
	scopeExcluded := map[string]int{}
	unmeasured, outside, loss := map[graph.EdgeKind]int{}, map[graph.EdgeKind]int{}, map[string]int{}
	goEdges := 0
	for _, e := range edges {
		source := byID[e.From]
		if source == nil || source.Language != "go" && !strings.HasSuffix(source.FilePath, ".go") {
			continue
		}
		goEdges++
		if !rebuildSupported(e.Kind) {
			unmeasured[e.Kind]++
			continue
		}
		file := source.FilePath
		if !covered[file] {
			outside[e.Kind]++
			continue
		}
		from, to := mapping[e.From], mapping[e.To]
		if to == "" {
			to = aliases[e.To]
		}
		if target := byID[e.To]; target != nil && target.Kind == graph.KindBuiltin {
			scopeExcluded[string(e.Kind)+":builtin_target"]++
			continue
		}
		if from != "" {
			if e.Kind == graph.EdgeImplements {
				if declared[from].Kind != string(graph.KindType) {
					scopeExcluded["implements:non_concrete_source"]++
					continue
				}
				if to != "" && declared[to].Line == 0 {
					scopeExcluded["implements:external_target_without_method_set_truth"]++
					continue
				}
			} else if declared[from].Kind != string(graph.KindFunction) && declared[from].Kind != string(graph.KindMethod) {
				scopeExcluded[string(e.Kind)+":non_callable_source"]++
				continue
			}
		}
		if from != "" && from == to {
			scopeExcluded[string(e.Kind)+":self_target_omitted_by_projection"]++
			continue
		}
		if from == "" || to == "" {
			reason := string(e.Kind) + ":"
			switch {
			case from == "" && to == "":
				reason += "both_endpoints"
			case from == "":
				reason += "source"
			default:
				reason += "target"
			}
			loss[reason]++
			continue
		}
		line := e.Line
		if e.Kind == graph.EdgeImplements {
			line = declared[from].Line
		}
		if line <= 0 {
			loss[string(e.Kind)+":missing_use_line"]++
			continue
		}
		heuristic = append(heuristic, rebuildRelation{Kind: e.Kind, Source: from, File: file, Line: line, Target: to})
	}
	require.NotEmpty(t, compiler, "zero compared compiler relations is no work")
	require.NotEmpty(t, heuristic, "zero compared heuristic relations is no work")
	funcValues := rebuildFuncValueReferences(heuristic, compiler, declared)
	rebuildSort(heuristic)
	rebuildSort(compiler)
	rebuildJSONL(t, filepath.Join(out, name+"-mapped-relations.jsonl"), heuristic)
	rebuildJSONL(t, filepath.Join(out, name+"-comparable-compiler.jsonl"), compiler)
	h, c := rebuildReadRelations(t, filepath.Join(out, name+"-mapped-relations.jsonl")), rebuildReadRelations(t, filepath.Join(out, name+"-comparable-compiler.jsonl"))
	require.Equal(t, len(heuristic), len(h))
	require.Equal(t, len(compiler), len(c))
	counts, duplicates := rebuildCompare(h, c)
	inventory := rebuildInventory(nodes, edges)
	result := map[string]any{"inventory": inventory, "counts": counts, "rates": map[graph.EdgeKind]rebuildRate{graph.EdgeCalls: rebuildRateOf(counts[graph.EdgeCalls]), graph.EdgeReferences: rebuildRateOf(counts[graph.EdgeReferences])}, "references_split": rebuildReferenceSplit(h, c, declared), "compared_heuristic_rows": len(h), "compared_compiler_rows": len(c), "duplicate_relation_rows": duplicates, "all_go_source_edge_rows": goEdges, "unmeasured_go_edge_kinds": unmeasured, "outside_compiler_file_coverage": outside, "graph_edge_mapping_loss": loss, "graph_rows_outside_projection_scope": scopeExcluded, "graph_node_mapping_loss": nodeLoss, "assignment_node_mapping": assignmentNodes, "func_value_calls_as_references": funcValues, "mapped_graph_nodes": len(mapping), "ambiguous_external_aliases": ambiguousAliases, "compiler_unmeasured_kind_or_source": compilerExcluded}
	rebuildJSON(t, filepath.Join(out, name+"-counts.json"), result)
	return result
}

// rebuildFuncValueReferences relabels as a reference each compiler calls fact
// that a Gortex reference names at the same source, file, line and target,
// when the target is an in-repo function or method. The oracle maps every
// *types.Func use to EdgeCalls, including a function or method passed as a
// value, which Gortex stores as a reference. A fact that a Gortex call also
// names stays a call. It returns the number of facts relabeled.
func rebuildFuncValueReferences(heuristic, compiler []rebuildRelation, declared map[string]rebuildDeclaration) int {
	type use struct {
		kind                 graph.EdgeKind
		source, file, target string
		line                 int
	}
	key := func(r rebuildRelation, kind graph.EdgeKind) use {
		return use{kind, r.Source, r.File, r.Target, r.Line}
	}
	named := map[use]bool{}
	for _, h := range heuristic {
		named[key(h, h.Kind)] = true
	}
	moved := 0
	for i, c := range compiler {
		kind := declared[c.Target].Kind
		if c.Kind != graph.EdgeCalls || kind != string(graph.KindFunction) && kind != string(graph.KindMethod) {
			continue
		}
		if named[key(c, graph.EdgeReferences)] && !named[key(c, graph.EdgeCalls)] {
			compiler[i].Kind = graph.EdgeReferences
			moved++
		}
	}
	return moved
}

// rebuildCoveragePackage is one package entry of the saved oracle's
// compiler-coverage.json; test variants repeat the path.
type rebuildCoveragePackage struct {
	ID            string   `json:"id"`
	Path          string   `json:"path"`
	CompiledFiles []string `json:"compiled_files"`
}
type rebuildPackageSize struct {
	Path  string
	Bytes int64
	Files int
}

// rebuildLargestPackages ranks package paths by the bytes of their distinct
// compiled Go files, test variants included (the provider loads them with
// the package), largest first and by path on a tie, and returns the first n.
func rebuildLargestPackages(pkgs []rebuildCoveragePackage, sizes map[string]int64, n int) []rebuildPackageSize {
	files := map[string]map[string]bool{}
	for _, p := range pkgs {
		if files[p.Path] == nil {
			files[p.Path] = map[string]bool{}
		}
		for _, f := range p.CompiledFiles {
			files[p.Path][f] = true
		}
	}
	out := make([]rebuildPackageSize, 0, len(files))
	for path, set := range files {
		size := rebuildPackageSize{Path: path, Files: len(set)}
		for f := range set {
			size.Bytes += sizes[f]
		}
		out = append(out, size)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bytes != out[j].Bytes {
			return out[i].Bytes > out[j].Bytes
		}
		return out[i].Path < out[j].Path
	})
	return out[:min(n, len(out))]
}

// rebuildCoverageScope is the saved coverage's package list the provider
// phase sizes and ranks. Test mains (".test" paths) always leave it: their
// testmain.go sits in the build cache and "p.test" is not a loadable path.
// When the provider loads no tests, test variants ("p [p.test]" IDs,
// external test packages included) leave it too, so test bytes do not choose
// or size a sampled package; go/packages lists _test.go files only in those
// entries. That needs each entry's ID, so an entry without one (an older
// coverage file) is refused.
func rebuildCoverageScope(pkgs []rebuildCoveragePackage, includeTest bool) ([]rebuildCoveragePackage, error) {
	out := make([]rebuildCoveragePackage, 0, len(pkgs))
	for _, p := range pkgs {
		if strings.HasSuffix(p.Path, ".test") {
			continue
		}
		if !includeTest {
			if p.ID == "" {
				return nil, fmt.Errorf("coverage package %s has no id: test variants cannot be left out", p.Path)
			}
			if strings.Contains(p.ID, " [") {
				continue
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// rebuildPackagesLoad is the provider's package loader for harness runs:
// one build job, a read-only module graph, the recipe's build tags, GOOS and
// CGO_ENABLED when set, and, when the recipe names the harness file in the
// corpus, that file overlaid with an ignored stub so the compiler does not
// see it.
func rebuildPackagesLoad(opts rebuildOptions) func(*packages.Config, ...string) ([]*packages.Package, error) {
	return func(c *packages.Config, patterns ...string) ([]*packages.Package, error) {
		c.BuildFlags = append(c.BuildFlags, "-p=1", "-mod=readonly")
		if len(opts.BuildTags) > 0 {
			c.BuildFlags = append(c.BuildFlags, "-tags="+strings.Join(opts.BuildTags, ","))
		}
		if opts.GOOS != "" || opts.CGOEnabled != "" {
			if c.Env == nil {
				c.Env = os.Environ()
			}
			if opts.GOOS != "" {
				c.Env = append(c.Env, "GOOS="+opts.GOOS)
			}
			if opts.CGOEnabled != "" {
				c.Env = append(c.Env, "CGO_ENABLED="+opts.CGOEnabled)
			}
		}
		if opts.Harness != "" {
			c.Overlay = map[string][]byte{filepath.Join(opts.Root, filepath.FromSlash(opts.Harness)): []byte("//go:build ignore\n\npackage goanalysis\n")}
		}
		return packages.Load(c, patterns...)
	}
}

// rebuildLoadedPackage is one package a provider's type-checking load
// returned, kept as strings so the run holds no compiler data.
type rebuildLoadedPackage struct {
	ID, Path        string
	Files           []string // compiled Go files, absolute
	Imports         []string // import paths
	Errors          int
	IllTyped, Typed bool // Typed: the load returned type information
}

// rebuildRecordLoads wraps a package loader and records every package of its
// type-checking loads (NeedTypes) into loaded. Metadata-only loads, such as
// the dependency index, are not recorded. Concurrent loads append under one
// lock; read loaded only after the loads return.
func rebuildRecordLoads(load func(*packages.Config, ...string) ([]*packages.Package, error), loaded *[]rebuildLoadedPackage) func(*packages.Config, ...string) ([]*packages.Package, error) {
	var mu sync.Mutex
	return func(c *packages.Config, patterns ...string) ([]*packages.Package, error) {
		pkgs, err := load(c, patterns...)
		if c.Mode&packages.NeedTypes == 0 {
			return pkgs, err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, pkg := range pkgs {
			*loaded = append(*loaded, rebuildLoadedPackage{ID: pkg.ID, Path: pkg.PkgPath, Files: slices.Clone(pkg.CompiledGoFiles), Imports: slices.Sorted(maps.Keys(pkg.Imports)), Errors: len(pkg.Errors), IllTyped: pkg.IllTyped, Typed: pkg.TypesInfo != nil})
		}
		return pkgs, err
	}
}

// rebuildFallback counts what the provider's loads (loaded) leave to the
// heuristic graph in store: the files of packages with load errors, ill-typed
// or without type information, the indexed Go files outside every loaded
// package (test files counted apart), and the edges from those files the
// provider did not write (semantic_source), by kind.
func rebuildFallback(store graph.Store, root, provider string, loaded []rebuildLoadedPackage) map[string]any {
	inLoad, failed := map[string]bool{}, map[string]bool{}
	failedPackages := 0
	for _, p := range loaded {
		bad := p.Errors > 0 || p.IllTyped || !p.Typed
		if bad {
			failedPackages++
		}
		for _, f := range p.Files {
			rel := relativePath(f, root)
			inLoad[rel] = true
			if bad {
				failed[rel] = true
			}
		}
	}
	fileOf := map[string]string{}
	outside, outsideTests := map[string]bool{}, map[string]bool{}
	for _, n := range store.AllNodes() {
		fileOf[n.ID] = n.FilePath
		if !strings.HasSuffix(n.FilePath, ".go") || inLoad[n.FilePath] {
			continue
		}
		if strings.HasSuffix(n.FilePath, "_test.go") {
			outsideTests[n.FilePath] = true
		} else {
			outside[n.FilePath] = true
		}
	}
	failedEdges, outsideEdges, outsideTestEdges := map[graph.EdgeKind]int{}, map[graph.EdgeKind]int{}, map[graph.EdgeKind]int{}
	for _, e := range store.AllEdges() {
		if e.Meta["semantic_source"] == provider {
			continue
		}
		switch file := fileOf[e.From]; {
		case failed[file]:
			failedEdges[e.Kind]++
		case outside[file]:
			outsideEdges[e.Kind]++
		case outsideTests[file]:
			outsideTestEdges[e.Kind]++
		}
	}
	return map[string]any{
		"loaded_packages": len(loaded), "failed_packages": failedPackages,
		"failed_package_files": slices.Sorted(maps.Keys(failed)), "heuristic_edges_failed_package_files": failedEdges,
		"outside_loaded_files": slices.Sorted(maps.Keys(outside)), "heuristic_edges_outside_loaded_files": outsideEdges,
		"outside_loaded_test_files": len(outsideTests), "heuristic_edges_outside_loaded_test_files": outsideTestEdges,
	}
}

// rebuildEditProbe times EnrichFilesContext, the indexer's per-file entry
// (internal/indexer/indexer.go, semanticMgr.EnrichFiles), on one file of
// each of the five largest loaded packages, ranked by non-test compiled
// bytes, and once more on that file plus one file of each in-repo package
// that imports it, in one call. Importers come from the provider's own load
// (loaded); a file is preferred over a test file.
func rebuildEditProbe(t *testing.T, provider *Provider, store graph.Store, root string, loaded []rebuildLoadedPackage) map[string]any {
	t.Helper()
	files, importers := map[string][]string{}, map[string]map[string]bool{}
	sizes := map[string]int64{}
	ranked := []rebuildCoveragePackage{}
	for _, p := range loaded {
		if strings.HasSuffix(p.Path, ".test") {
			continue
		}
		for _, f := range p.Files {
			if _, ok := sizes[f]; !ok {
				info, e := os.Stat(f)
				require.NoError(t, e)
				sizes[f] = info.Size()
			}
			files[p.Path] = append(files[p.Path], relativePath(f, root))
		}
		for _, imp := range p.Imports {
			if imp == p.Path {
				continue
			}
			if importers[imp] == nil {
				importers[imp] = map[string]bool{}
			}
			importers[imp][p.Path] = true
		}
		if !strings.Contains(p.ID, " [") {
			ranked = append(ranked, rebuildCoveragePackage{ID: p.ID, Path: p.Path, CompiledFiles: p.Files})
		}
	}
	order := func(file string) string {
		if strings.HasSuffix(file, "_test.go") {
			return "1" + file
		}
		return "0" + file
	}
	pick := func(path string) string {
		return slices.MinFunc(files[path], func(a, b string) int { return cmp.Compare(order(a), order(b)) })
	}
	rows := []map[string]any{}
	for _, pkg := range rebuildLargestPackages(ranked, sizes, 5) {
		edit := pick(pkg.Path)
		recheck := []string{edit}
		for _, imp := range slices.Sorted(maps.Keys(importers[pkg.Path])) {
			recheck = append(recheck, pick(imp))
		}
		rows = append(rows, map[string]any{
			"path": pkg.Path, "compiled_bytes": pkg.Bytes, "edit_file": edit, "importers": len(recheck) - 1,
			"edit":           rebuildTimeEnrichFiles(t, provider, store, root, []string{edit}),
			"with_importers": rebuildTimeEnrichFiles(t, provider, store, root, recheck),
		})
	}
	return map[string]any{
		"entry":            "EnrichFilesContext loads the files' packages and replaces their semantic binding types; it adds no edges",
		"importer_recheck": "the product does not recheck importers on an edit today; with_importers is what one such recheck call would cost",
		"kind":             "wall time and in-process Go heap above the post-GC baseline, 200ms sampling; not a daemon RSS",
		"packages":         rows,
	}
}

// rebuildTimeEnrichFiles runs one EnrichFilesContext call on files and
// records its wall time and Go heap peak above the post-GC baseline.
func rebuildTimeEnrichFiles(t *testing.T, provider *Provider, store graph.Store, root string, files []string) map[string]any {
	t.Helper()
	runtime.GC()
	debug.FreeOSMemory()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	start := time.Now()
	peak, samples, e := rebuildHeapPeak(func() error {
		_, err := provider.EnrichFilesContext(context.Background(), store, "", root, files)
		return err
	})
	wallNS := time.Since(start).Nanoseconds()
	require.NoError(t, e)
	return map[string]any{"files": len(files), "wall_ns": wallNS, "heap_alloc_baseline": base.HeapAlloc, "peak_heap_alloc_sampled": peak, "peak_heap_above_baseline": peak - min(peak, base.HeapAlloc), "heap_sample_count": samples}
}

// rebuildCopyGraph copies the nodes and edges of store, each with its own
// Meta map, so a provider pass on the copy changes nothing in store.
func rebuildCopyGraph(store graph.Store) ([]*graph.Node, []*graph.Edge) {
	nodes, edges := store.AllNodes(), store.AllEdges()
	nodeCopies, edgeCopies := make([]*graph.Node, len(nodes)), make([]*graph.Edge, len(edges))
	for i, n := range nodes {
		c := *n
		c.Meta = maps.Clone(n.Meta)
		nodeCopies[i] = &c
	}
	for i, e := range edges {
		c := *e
		c.Meta = maps.Clone(e.Meta)
		edgeCopies[i] = &c
	}
	return nodeCopies, edgeCopies
}

// rebuildProviderEdgeSet is the sorted from, to, kind, line rows of the
// edges the provider wrote (semantic_source).
func rebuildProviderEdgeSet(edges []*graph.Edge, provider string) []string {
	rows := []string{}
	for _, e := range edges {
		if e.Meta["semantic_source"] == provider {
			rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%d", e.From, e.To, e.Kind, e.Line))
		}
	}
	slices.Sort(rows)
	return rows
}

// rebuildCompareEdgeSets counts the rows each sorted edge set holds more
// often than the other, with up to 20 examples of each side.
func rebuildCompareEdgeSets(first, second []string) map[string]any {
	diff := map[string]int{}
	for _, row := range first {
		diff[row]++
	}
	for _, row := range second {
		diff[row]--
	}
	onlyFirst, onlySecond := 0, 0
	firstExamples, secondExamples := []string{}, []string{}
	for _, row := range slices.Sorted(maps.Keys(diff)) {
		switch n := diff[row]; {
		case n > 0:
			onlyFirst += n
			if len(firstExamples) < 20 {
				firstExamples = append(firstExamples, row)
			}
		case n < 0:
			onlySecond -= n
			if len(secondExamples) < 20 {
				secondExamples = append(secondExamples, row)
			}
		}
	}
	return map[string]any{"first_rows": len(first), "second_rows": len(second), "only_first": onlyFirst, "only_second": onlySecond, "only_first_examples": firstExamples, "only_second_examples": secondExamples}
}

// rebuildProviderRepeat runs a fresh provider at full scope on a store built
// from a copy of the indexed graph (rebuildCopyGraph) and compares its edge
// set with the first pass's (first).
func rebuildProviderRepeat(t *testing.T, opts rebuildOptions, nodes []*graph.Node, edges []*graph.Edge, first []string) map[string]any {
	t.Helper()
	store := graph.New()
	store.AddBatch(nodes, edges)
	provider := NewProvider(ModeTypeCheck, rebuildProviderTests(opts), zap.NewNop())
	defer func() { require.NoError(t, provider.Close()) }()
	provider.packagesLoad = rebuildPackagesLoad(opts)
	res, err := provider.EnrichRepoContext(context.Background(), store, "", opts.Root, nil)
	require.NoError(t, err)
	out := rebuildCompareEdgeSets(first, rebuildProviderEdgeSet(store.AllEdges(), provider.Name()))
	out["second_enrich_result"] = res
	return out
}

// rebuildHeapPeak runs work while it samples the Go heap every 200ms, as
// the run's own sampler does, and returns the largest HeapAlloc seen,
// including one reading after work returns, and the number of samples.
func rebuildHeapPeak(work func() error) (uint64, int, error) {
	var peak uint64
	samples := 0
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				peak = max(peak, m.HeapAlloc)
				samples++
			}
		}
	}()
	stopped := false
	finish := func() {
		if !stopped {
			stopped = true
			close(stop)
			<-done
		}
	}
	defer finish() // also when work stops the test
	err := work()
	finish()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return max(peak, m.HeapAlloc), samples, err
}

// rebuildProviderRun runs the go-types provider at full scope on the indexed
// graph through EnrichRepoContext, the entry the semantic manager calls for a
// repository, and classifies the result in the find_usages view twice: the
// provider's own edges (semantic_source go-types: the edges it added and the
// heuristic edges it confirmed) and the whole graph after enrichment. It
// records the pass's wall time, Go heap peak, process memory and graph
// counts.
// rebuildProviderScope is the covered set and compiler facts the provider
// phase is compared on: without test files when the provider loads none, so
// their facts do not count as provider misses and their graph rows count as
// outside coverage. The inputs are not changed.
func rebuildProviderScope(covered map[string]bool, facts []rebuildRelation, includeTest bool) (map[string]bool, []rebuildRelation) {
	if includeTest {
		return covered, facts
	}
	scoped := make(map[string]bool, len(covered))
	for file, ok := range covered {
		if !strings.HasSuffix(file, "_test.go") {
			scoped[file] = ok
		}
	}
	kept := make([]rebuildRelation, 0, len(facts))
	for _, fact := range facts {
		if !strings.HasSuffix(fact.File, "_test.go") {
			kept = append(kept, fact)
		}
	}
	return scoped, kept
}

// rebuildTestsFidelity names the provider phase's includeTest for provider.json.
func rebuildTestsFidelity(includeTest bool) string {
	if includeTest {
		return "test files and external test variants loaded (NewProvider includeTest=true, recipe ProviderTests); a default daemon pass leaves them out unless GORTEX_GO_TYPES_TESTS=1 (internal/serverstack/shared_server.go goTypesIncludeTests)"
	}
	return "test files and external test variants not loaded (NewProvider includeTest=false, recipe ProviderTests), as in a default daemon pass (internal/serverstack/shared_server.go goTypesIncludeTests)"
}

// rebuildBuildFidelity names the provider phase's package-load setup.
func rebuildBuildFidelity(opts rebuildOptions) string {
	out := "go/packages build flags -p=1 -mod=readonly"
	if len(opts.BuildTags) > 0 {
		out += " -tags=" + strings.Join(opts.BuildTags, ",")
	}
	if opts.GOOS != "" {
		out += ", GOOS=" + opts.GOOS
	}
	if opts.CGOEnabled != "" {
		out += ", CGO_ENABLED=" + opts.CGOEnabled
	}
	if opts.Harness == "" {
		return out + ", no harness overlay (non-Gortex corpus) (rebuildPackagesLoad)"
	}
	return out + ", harness file overlaid with an ignored stub (rebuildPackagesLoad)"
}

// rebuildSameSiteGroup is a mixed site of the enriched usage edges: one
// (From, Line, Kind) whose edges include a provider edge and at least one
// other source's edge to a target no provider edge at the site names. Dropped
// holds those other edges.
type rebuildSameSiteGroup struct {
	From    string
	Line    int
	Kind    graph.EdgeKind
	Edges   []*graph.Edge
	Dropped []*graph.Edge
}

// rebuildSameSite groups the calls and references edges by (From, Line,
// Kind) and returns the mixed groups (rebuildSameSiteGroup) ordered by site.
// An edge belongs to the provider when its semantic_source is provider.
func rebuildSameSite(edges []*graph.Edge, provider string) []rebuildSameSiteGroup {
	type site struct {
		from string
		line int
		kind graph.EdgeKind
	}
	bySite := map[site][]*graph.Edge{}
	for _, e := range edges {
		if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeReferences {
			key := site{e.From, e.Line, e.Kind}
			bySite[key] = append(bySite[key], e)
		}
	}
	groups := []rebuildSameSiteGroup{}
	for key, group := range bySite {
		named := map[string]bool{}
		for _, e := range group {
			if e.Meta["semantic_source"] == provider {
				named[e.To] = true
			}
		}
		if len(named) == 0 {
			continue
		}
		var dropped []*graph.Edge
		for _, e := range group {
			if e.Meta["semantic_source"] != provider && !named[e.To] {
				dropped = append(dropped, e)
			}
		}
		if len(dropped) > 0 {
			groups = append(groups, rebuildSameSiteGroup{From: key.from, Line: key.line, Kind: key.kind, Edges: group, Dropped: dropped})
		}
	}
	slices.SortFunc(groups, func(a, b rebuildSameSiteGroup) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Kind, b.Kind))
	})
	return groups
}

// rebuildSameSiteCounts counts the mixed groups and their dropped edges by
// kind, by origin ("none" when empty) and by unresolved or external target
// (an ext:: node or a graph stub).
func rebuildSameSiteCounts(groups []rebuildSameSiteGroup) map[string]any {
	byKind, byOrigin := map[graph.EdgeKind]int{}, map[string]int{}
	dropped, unresolved, external := 0, 0, 0
	for _, g := range groups {
		for _, e := range g.Dropped {
			dropped++
			byKind[e.Kind]++
			byOrigin[cmp.Or(e.Origin, "none")]++
			switch {
			case graph.IsUnresolvedTarget(e.To):
				unresolved++
			case strings.HasPrefix(e.To, "ext::") || graph.IsStub(e.To):
				external++
			}
		}
	}
	return map[string]any{"mixed_groups": len(groups), "dropped_edges": dropped, "dropped_by_kind": byKind, "dropped_by_origin": byOrigin, "dropped_unresolved_targets": unresolved, "dropped_external_targets": external}
}

// rebuildSameSiteSample is one mixed group of same-site-samples.jsonl.
type rebuildSameSiteSample struct {
	From  string                      `json:"from"`
	Line  int                         `json:"line"`
	Kind  graph.EdgeKind              `json:"kind"`
	Edges []rebuildSameSiteSampleEdge `json:"edges"`
}

type rebuildSameSiteSampleEdge struct {
	To              string `json:"to"`
	Origin          string `json:"origin"`
	ConfidenceLabel string `json:"confidence_label"`
	SemanticSource  any    `json:"semantic_source,omitempty"`
	Dropped         bool   `json:"dropped"`
}

// rebuildSameSiteVariant writes same-site-counts.json and up to 50 mixed
// groups, spread evenly over the site order, to same-site-samples.jsonl, and
// classifies the enriched usage edges without the groups' dropped edges as
// "enriched-usage-samesite-dropped". Retargeting a dropped edge to the
// provider's target at its site gives the same relation set, since the
// provider edge is already there.
func rebuildSameSiteVariant(t *testing.T, groups []rebuildSameSiteGroup, out string, nodes []*graph.Node, usage []*graph.Edge, decls []rebuildDeclaration, covered map[string]bool, saved []rebuildRelation) map[string]any {
	t.Helper()
	rebuildJSON(t, filepath.Join(out, "same-site-counts.json"), rebuildSameSiteCounts(groups))
	n := min(50, len(groups))
	samples := make([]rebuildSameSiteSample, 0, n)
	drop := map[*graph.Edge]bool{}
	for _, g := range groups {
		for _, e := range g.Dropped {
			drop[e] = true
		}
	}
	for i := range n {
		g := groups[i*len(groups)/n]
		s := rebuildSameSiteSample{From: g.From, Line: g.Line, Kind: g.Kind}
		for _, e := range g.Edges {
			s.Edges = append(s.Edges, rebuildSameSiteSampleEdge{To: e.To, Origin: e.Origin, ConfidenceLabel: e.ConfidenceLabel, SemanticSource: e.Meta["semantic_source"], Dropped: drop[e]})
		}
		samples = append(samples, s)
	}
	rebuildJSONL(t, filepath.Join(out, "same-site-samples.jsonl"), samples)
	kept := make([]*graph.Edge, 0, len(usage))
	for _, e := range usage {
		if !drop[e] {
			kept = append(kept, e)
		}
	}
	result := rebuildClassify(t, "enriched-usage-samesite-dropped", out, nodes, kept, decls, covered, saved)
	return map[string]any{"rates": result["rates"], "references_split": result["references_split"]}
}

// Given hand-built usage edges, when rebuildSameSite groups them, then only
// the site with a provider edge and other-source edges to other targets is
// mixed: not the site whose other edge names the provider's target, not an
// other-source edge on another line, not a site with provider edges only.
func TestRebuildSameSiteGroups(t *testing.T) {
	own := map[string]any{"semantic_source": "go-types"}
	edges := []*graph.Edge{
		{From: "a.go::A", To: "b.go::X", Kind: graph.EdgeCalls, Line: 5, Meta: own},
		{From: "a.go::A", To: "b.go::Y", Kind: graph.EdgeCalls, Line: 5, Origin: "ast_resolved"},
		{From: "a.go::A", To: "ext::go:example.com/x::Y", Kind: graph.EdgeCalls, Line: 5, Origin: "ast_inferred"},
		{From: "a.go::A", To: "unresolved::Y", Kind: graph.EdgeCalls, Line: 5},
		{From: "a.go::A", To: "b.go::X", Kind: graph.EdgeReferences, Line: 5, Origin: "ast_resolved"},
		{From: "a.go::A", To: "b.go::X", Kind: graph.EdgeReferences, Line: 6, Meta: own},
		{From: "a.go::A", To: "b.go::X", Kind: graph.EdgeReferences, Line: 6, Origin: "ast_resolved"},
		{From: "a.go::A", To: "b.go::X", Kind: graph.EdgeCalls, Line: 7, Meta: own},
		{From: "a.go::A", To: "b.go::Y", Kind: graph.EdgeCalls, Line: 8, Origin: "ast_resolved"},
		{From: "a.go::B", To: "b.go::X", Kind: graph.EdgeCalls, Line: 3, Meta: own},
		{From: "a.go::B", To: "b.go::W", Kind: graph.EdgeCalls, Line: 3, Meta: own},
	}
	groups := rebuildSameSite(edges, "go-types")
	require.Len(t, groups, 1)
	g := groups[0]
	require.Equal(t, []any{"a.go::A", 5, graph.EdgeCalls, 4}, []any{g.From, g.Line, g.Kind, len(g.Edges)})
	require.Equal(t, edges[1:4], g.Dropped)
	require.Equal(t, map[string]any{
		"mixed_groups": 1, "dropped_edges": 3,
		"dropped_by_kind":            map[graph.EdgeKind]int{graph.EdgeCalls: 3},
		"dropped_by_origin":          map[string]int{"ast_resolved": 1, "ast_inferred": 1, "none": 1},
		"dropped_unresolved_targets": 1, "dropped_external_targets": 1,
	}, rebuildSameSiteCounts(groups))
}

// rebuildPairAwareDrop returns the dropped edges of the mixed groups that no
// provider edge stands for: a dropped edge stays when a provider edge in
// usage has its From, To and Kind on any line, and kept counts those.
func rebuildPairAwareDrop(groups []rebuildSameSiteGroup, usage []*graph.Edge, provider string) (drop []*graph.Edge, kept int) {
	type pair struct {
		from, to string
		kind     graph.EdgeKind
	}
	own := map[pair]bool{}
	for _, e := range usage {
		if e.Meta["semantic_source"] == provider {
			own[pair{e.From, e.To, e.Kind}] = true
		}
	}
	for _, g := range groups {
		for _, e := range g.Dropped {
			if own[pair{e.From, e.To, e.Kind}] {
				kept++
				continue
			}
			drop = append(drop, e)
		}
	}
	return drop, kept
}

// rebuildPairAwareVariant writes pair-aware-counts.json and classifies the
// enriched usage edges without the pair-aware drop (rebuildPairAwareDrop) as
// "enriched-usage-pairaware-dropped".
func rebuildPairAwareVariant(t *testing.T, provider string, groups []rebuildSameSiteGroup, out string, nodes []*graph.Node, usage []*graph.Edge, decls []rebuildDeclaration, covered map[string]bool, saved []rebuildRelation) map[string]any {
	t.Helper()
	drop, kept := rebuildPairAwareDrop(groups, usage, provider)
	rebuildJSON(t, filepath.Join(out, "pair-aware-counts.json"), map[string]any{"mixed_groups": len(groups), "dropped_edges": len(drop), "kept_pair_on_another_line": kept})
	dropped := make(map[*graph.Edge]bool, len(drop))
	for _, e := range drop {
		dropped[e] = true
	}
	rest := make([]*graph.Edge, 0, len(usage))
	for _, e := range usage {
		if !dropped[e] {
			rest = append(rest, e)
		}
	}
	result := rebuildClassify(t, "enriched-usage-pairaware-dropped", out, nodes, rest, decls, covered, saved)
	return map[string]any{"rates": result["rates"], "references_split": result["references_split"]}
}

// rebuildPairRates compares heuristic and compiler relations at pair level: a
// relation is its kind, source and target, whatever its file and line.
func rebuildPairRates(h, c []rebuildRelation) map[graph.EdgeKind]rebuildRate {
	pairs := func(rs []rebuildRelation) []rebuildRelation {
		out := make([]rebuildRelation, len(rs))
		for i, r := range rs {
			out[i] = rebuildRelation{Kind: r.Kind, Source: r.Source, Target: r.Target}
		}
		return out
	}
	counts, _ := rebuildCompare(pairs(h), pairs(c))
	return map[graph.EdgeKind]rebuildRate{graph.EdgeCalls: rebuildRateOf(counts[graph.EdgeCalls]), graph.EdgeReferences: rebuildRateOf(counts[graph.EdgeReferences])}
}

// rebuildPairRatesOf reads the relations rebuildClassify wrote under name and
// rates them at pair level (rebuildPairRates).
func rebuildPairRatesOf(t *testing.T, out, name string) map[graph.EdgeKind]rebuildRate {
	t.Helper()
	return rebuildPairRates(rebuildReadRelations(t, filepath.Join(out, name+"-mapped-relations.jsonl")), rebuildReadRelations(t, filepath.Join(out, name+"-comparable-compiler.jsonl")))
}

// Given hand-built usage edges with one mixed site, when the pair-aware drop
// runs, then a heuristic edge whose caller, target and kind a provider edge
// has on another line stays, one whose pair no provider edge has is dropped,
// and a provider edge of the same pair under another kind is no match.
func TestRebuildPairAwareDrop(t *testing.T) {
	own := map[string]any{"semantic_source": "go-types"}
	edges := []*graph.Edge{
		{From: "a.go::A", To: "b.go::X", Kind: graph.EdgeReferences, Line: 5, Meta: own},
		{From: "a.go::A", To: "b.go::Y", Kind: graph.EdgeReferences, Line: 5, Origin: "ast_resolved"},
		{From: "a.go::A", To: "b.go::Z", Kind: graph.EdgeReferences, Line: 5, Origin: "ast_resolved"},
		{From: "a.go::A", To: "b.go::W", Kind: graph.EdgeReferences, Line: 5, Origin: "ast_resolved"},
		{From: "a.go::A", To: "b.go::Y", Kind: graph.EdgeReferences, Line: 9, Meta: own},
		{From: "a.go::A", To: "b.go::W", Kind: graph.EdgeCalls, Line: 9, Meta: own},
	}
	groups := rebuildSameSite(edges, "go-types")
	require.Len(t, groups, 1)
	drop, kept := rebuildPairAwareDrop(groups, edges, "go-types")
	require.Equal(t, []*graph.Edge{edges[2], edges[3]}, drop)
	require.Equal(t, 1, kept)
}

// Given the same caller-target pair on two lines on both sides and a pair only
// the heuristic side holds, when rated at pair level, then the two lines count
// once and the precision is one of two pairs.
func TestRebuildPairRates(t *testing.T) {
	h := []rebuildRelation{
		{Kind: graph.EdgeCalls, Source: "A", File: "a.go", Line: 3, Target: "X"},
		{Kind: graph.EdgeCalls, Source: "A", File: "a.go", Line: 4, Target: "X"},
		{Kind: graph.EdgeCalls, Source: "A", File: "a.go", Line: 5, Target: "Y"},
	}
	c := []rebuildRelation{
		{Kind: graph.EdgeCalls, Source: "A", File: "a.go", Line: 3, Target: "X"},
		{Kind: graph.EdgeCalls, Source: "A", File: "a.go", Line: 7, Target: "X"},
	}
	rates := rebuildPairRates(h, c)[graph.EdgeCalls]
	require.Equal(t, rebuildCounts{Agree: 1, HeuristicOnly: 1}, rates.rebuildCounts)
	require.Equal(t, []float64{0.5, 1}, []float64{rates.Precision, rates.Recall})
}

func rebuildProviderRun(t *testing.T, provider *Provider, opts rebuildOptions, store graph.Store, decls []rebuildDeclaration, covered map[string]bool, saved []rebuildRelation) map[string]any {
	t.Helper()
	nodesBefore, edgesBefore := store.NodeCount(), store.EdgeCount()
	runtime.GC()
	debug.FreeOSMemory()
	memBefore := platform.ReadProcessMemory()
	var res *semantic.EnrichResult
	start := time.Now()
	peak, samples, err := rebuildHeapPeak(func() error {
		var e error
		res, e = provider.EnrichRepoContext(context.Background(), store, "", opts.Root, nil)
		return e
	})
	wallNS := time.Since(start).Nanoseconds()
	memAfter := platform.ReadProcessMemory()
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.Degraded, res.DegradedReason)
	require.False(t, res.Partial, res.AbortReason)
	nodes, edges := store.AllNodes(), store.AllEdges()
	if opts.ProviderEdgeDump {
		rebuildJSONL(t, filepath.Join(opts.Out, "provider-edges.jsonl"), edges)
	}
	own := []*graph.Edge{}
	ownKinds := map[graph.EdgeKind]int{}
	for _, e := range edges {
		if e.Meta["semantic_source"] == provider.Name() {
			own = append(own, e)
			ownKinds[e.Kind]++
		}
	}
	require.NotEmpty(t, own, "zero provider edges is no work")
	usage := rebuildUsageEdges(edges)
	enriched := rebuildClassify(t, "enriched-usage", opts.Out, nodes, usage, decls, covered, saved)
	fromProvider := rebuildClassify(t, "provider-usage", opts.Out, nodes, rebuildUsageEdges(own), decls, covered, saved)
	fmt.Printf("P0_PROVIDER wall_ns=%d added=%d confirmed=%d provider_edges=%d nodes=%d->%d edges=%d->%d\n", wallNS, res.EdgesAdded, res.EdgesConfirmed, len(own), nodesBefore, len(nodes), edgesBefore, len(edges))
	fmt.Printf("P0_PROVIDER_USAGE %v\nP0_ENRICHED_USAGE %v\n", fromProvider["rates"], enriched["rates"])
	run := map[string]any{
		"fidelity": map[string]string{
			"tests":   rebuildTestsFidelity(rebuildProviderTests(opts)),
			"build":   rebuildBuildFidelity(opts),
			"store":   "in-memory graph.New store; the heap peak and process memory are absolute and include the indexed graph and the oracle data held by the run",
			"context": "context.Background: no enrichment admission hint (node census) and no apply gate on the context",
		},
		"enrich_result": res, "wall_ns": wallNS, "peak_heap_alloc_sampled": peak, "heap_sample_count": samples,
		"memory_before": memBefore, "memory_after": memAfter,
		"nodes_before": nodesBefore, "edges_before": edgesBefore, "nodes_after": len(nodes), "edges_after": len(edges),
		"provider_edges": len(own), "provider_edge_kinds": ownKinds,
		"provider_usage": map[string]any{"rates": fromProvider["rates"], "references_split": fromProvider["references_split"]},
		"enriched_usage": map[string]any{"rates": enriched["rates"], "references_split": enriched["references_split"]},
	}
	if !opts.ProviderSameSiteVariant && !opts.ProviderPairAwareDrop {
		return run
	}
	groups := rebuildSameSite(usage, provider.Name())
	scored := []string{"provider-usage", "enriched-usage"}
	if opts.ProviderSameSiteVariant {
		run["enriched_usage_samesite_dropped"] = rebuildSameSiteVariant(t, groups, opts.Out, nodes, usage, decls, covered, saved)
		scored = append(scored, "enriched-usage-samesite-dropped")
	}
	if opts.ProviderPairAwareDrop {
		run["enriched_usage_pairaware_dropped"] = rebuildPairAwareVariant(t, provider.Name(), groups, opts.Out, nodes, usage, decls, covered, saved)
		pairRates := map[string]any{}
		for _, name := range append(scored, "enriched-usage-pairaware-dropped") {
			pairRates[name] = rebuildPairRatesOf(t, opts.Out, name)
		}
		run["pair_rates"] = pairRates
	}
	return run
}

// rebuildPackageSamples loads each of the five largest packages on its own
// through the provider's compiler load (the root package from source, its
// dependencies from export data, test variants included) and records its Go
// heap peak above the post-GC baseline. It is a sample for the daemon's
// 1.5 GiB question, not a daemon RSS measurement.
func rebuildPackageSamples(t *testing.T, provider *Provider, root string, pkgs []rebuildCoveragePackage) map[string]any {
	t.Helper()
	sizes := map[string]int64{}
	for _, p := range pkgs {
		for _, f := range p.CompiledFiles {
			if _, ok := sizes[f]; ok {
				continue
			}
			info, e := os.Stat(f)
			require.NoError(t, e)
			sizes[f] = info.Size()
		}
	}
	rows := []map[string]any{}
	for _, pkg := range rebuildLargestPackages(pkgs, sizes, 5) {
		runtime.GC()
		debug.FreeOSMemory()
		var base runtime.MemStats
		runtime.ReadMemStats(&base)
		var program compilerProgram
		start := time.Now()
		peak, samples, e := rebuildHeapPeak(func() error {
			var err error
			program, err = provider.loadCompilerProgram(context.Background(), root, nil, pkg.Path)
			return err
		})
		require.NoError(t, e)
		rows = append(rows, map[string]any{"path": pkg.Path, "compiled_bytes": pkg.Bytes, "compiled_files": pkg.Files, "loaded_packages": program.packages, "load_ns": time.Since(start).Nanoseconds(), "heap_alloc_baseline": base.HeapAlloc, "peak_heap_alloc_sampled": peak, "peak_heap_above_baseline": peak - min(peak, base.HeapAlloc), "heap_sample_count": samples})
		program = compilerProgram{}
	}
	return map[string]any{"kind": "sample: in-process Go heap above the post-GC baseline, 200ms sampling; not a daemon RSS", "packages": rows}
}

func rebuildCodeGraph(t *testing.T, path string) ([]*graph.Node, []*graph.Edge) {
	t.Helper()
	db, e := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&immutable=1")
	require.NoError(t, e)
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, e := db.Query("SELECT id,kind,name,COALESCE(qualified_name,''),COALESCE(file_path,''),COALESCE(language,''),COALESCE(start_line,0),COALESCE(end_line,0),COALESCE(start_column,0),COALESCE(end_column,0) FROM nodes ORDER BY id")
	require.NoError(t, e)
	nodes := []*graph.Node{}
	for rows.Next() {
		n := &graph.Node{}
		require.NoError(t, rows.Scan(&n.ID, &n.Kind, &n.Name, &n.QualName, &n.FilePath, &n.Language, &n.StartLine, &n.EndLine, &n.StartColumn, &n.EndColumn))
		nodes = append(nodes, n)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	rows, e = db.Query("SELECT id,source,target,kind,COALESCE(line,0) FROM edges ORDER BY id")
	require.NoError(t, e)
	edges := []*graph.Edge{}
	for rows.Next() {
		var id int64
		x := &graph.Edge{}
		require.NoError(t, rows.Scan(&id, &x.From, &x.To, &x.Kind, &x.Line))
		edges = append(edges, x)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	return nodes, edges
}

// Given a saved oracle that stored a method receiver and a package-level
// variable both as variable with no owner, when its declarations are loaded,
// then the receiver becomes a param and maps to the method's receiver node,
// and the package-level variable stays a variable and maps to its node.
// Given an enum-member node of an iota block and its constant declaration,
// then the node maps to the declaration.
func TestRebuildMapNodesMapsEnumMembers(t *testing.T) {
	decls := []rebuildDeclaration{{ID: "go:a.go:4:2:Red", File: "a.go", Name: "Red", Kind: "constant", Line: 4, Column: 2, StartLine: 4, EndLine: 4}}
	nodes := []*graph.Node{{ID: "a.go::Red", Name: "Red", Kind: graph.KindEnumMember, FilePath: "a.go", Language: "go", StartLine: 3, EndLine: 6}}
	mapping, _, _ := rebuildMapNodes(nodes, decls)
	require.Equal(t, "go:a.go:4:2:Red", mapping["a.go::Red"])
}

func TestRebuildSavedReceiverKinds(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"), []byte(`package a

type T struct{}

var v int

func (r *T) M() {}
`), 0o644))
	decls := []rebuildDeclaration{
		{ID: "go:a.go:5:5:v", File: "a.go", Name: "v", Kind: "variable", Line: 5, Column: 5, StartLine: 5, EndLine: 5},
		{ID: "go:a.go:7:7:r", File: "a.go", Name: "r", Kind: "variable", Line: 7, Column: 7, StartLine: 7, EndLine: 7},
	}
	changed, err := rebuildSavedReceiverKinds(root, decls)
	require.NoError(t, err)
	require.Equal(t, 1, changed)
	require.Equal(t, "variable", decls[0].Kind)
	require.Equal(t, "param", decls[1].Kind)
	nodes := []*graph.Node{
		{ID: "a.go::v", Name: "v", Kind: graph.KindVariable, FilePath: "a.go", Language: "go", StartLine: 5, EndLine: 5},
		{ID: "a.go::T.M#param:r", Name: "r", Kind: graph.KindParam, FilePath: "a.go", Language: "go", StartLine: 7, EndLine: 7, Meta: map[string]any{"receiver": true}},
	}
	mapping, _, _ := rebuildMapNodes(nodes, decls)
	require.Equal(t, "go:a.go:5:5:v", mapping["a.go::v"])
	require.Equal(t, "go:a.go:7:7:r", mapping["a.go::T.M#param:r"])
	declared := map[string]rebuildDeclaration{}
	for _, d := range decls {
		declared[d.ID] = d
	}
	require.Equal(t, "local_param", rebuildTargetGroup("go:a.go:7:7:r", declared))
	require.Equal(t, "package_level", rebuildTargetGroup("go:a.go:5:5:v", declared))
}

// Given a saved oracle that stores a package var, a function's named result,
// a top-level literal's named result and a nested literal's named result as
// variable, when the saved kinds are rebuilt, then the function's and the
// top-level literal's results become param, and the package var and the
// nested literal's result stay variable, as the fresh path classes them.
func TestRebuildSavedResultKinds(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"), []byte(`package a

var v int

func F() (n int) {
	_ = func() (lr int) {
		_ = func() (nr int) { return }
		return
	}
	return
}
`), 0o644))
	decls := []rebuildDeclaration{
		{ID: "go:a.go:3:5:v", File: "a.go", Name: "v", Kind: "variable", Line: 3, Column: 5, StartLine: 3, EndLine: 3},
		{ID: "go:a.go:5:11:n", File: "a.go", Name: "n", Kind: "variable", Line: 5, Column: 11, StartLine: 5, EndLine: 5},
		{ID: "go:a.go:6:14:lr", File: "a.go", Name: "lr", Kind: "variable", Line: 6, Column: 14, StartLine: 6, EndLine: 6},
		{ID: "go:a.go:7:15:nr", File: "a.go", Name: "nr", Kind: "variable", Line: 7, Column: 15, StartLine: 7, EndLine: 7},
	}
	changed, err := rebuildSavedResultKinds(root, decls)
	require.NoError(t, err)
	require.Equal(t, 2, changed)
	var kinds []string
	for _, d := range decls {
		kinds = append(kinds, d.Kind)
	}
	require.Equal(t, []string{"variable", "param", "param", "variable"}, kinds)
}

func TestRebuildGoLinkAccuracy(t *testing.T) {
	if *rebuildAccuracyConfig == "" {
		t.Skip("isolated P0 accuracy requires -rebuild-accuracy-config")
	}
	var opts rebuildOptions
	data, e := os.ReadFile(*rebuildAccuracyConfig)
	require.NoError(t, e)
	require.NoError(t, json.Unmarshal(data, &opts))
	require.False(t, opts.Provider && (opts.SavedOracle == "" || opts.SavedGraph != ""), "Provider needs SavedOracle and a fresh index (no SavedGraph)")
	require.NoError(t, os.MkdirAll(opts.Out, 0700))
	require.NoError(t, rebuildCheckRecipe(opts))
	if opts.SavedOracle != "" {
		require.NoError(t, rebuildCheckSavedBuild(opts))
	}
	if opts.InputManifest != "" {
		extra, e := rebuildCheckManifest(opts.Root, opts.InputManifest, opts.Harness)
		require.NoError(t, e)
		fmt.Printf("P0_INPUT_MANIFEST input_commit=%s extra_go_files=%d\n", opts.InputCommit, len(extra))
		rebuildJSON(t, filepath.Join(opts.Out, "input-manifest-check.json"), map[string]any{"input_commit": opts.InputCommit, "manifest": opts.InputManifest, "matched": true, "extra_go_files": extra})
	}
	if opts.IndexOnly {
		rebuildIndexOnlyRun(t, opts)
		return
	}
	controlsStart := time.Now()
	controls := rebuildControls(t)
	controlsNS := time.Since(controlsStart).Nanoseconds()
	if t.Failed() {
		t.Fatal("accuracy controls failed; measurement not started")
	}
	rebuildJSON(t, filepath.Join(opts.Out, "controls.json"), controls)
	started := time.Now()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	stop, done := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var peakHeap uint64
	var samples, sampleNS int64
	go func() {
		defer close(done)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				at := time.Now()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				peakHeap = max(peakHeap, m.HeapAlloc)
				samples++
				sampleNS += time.Since(at).Nanoseconds()
			}
		}
	}()
	finishSampler := func() { once.Do(func() { close(stop); <-done }) }
	t.Cleanup(finishSampler)
	if opts.SavedOracle != "" {
		rebuildSavedOracleRun(t, opts, controls, controlsNS, started, before, finishSampler, &peakHeap, &samples, &sampleNS)
		return
	}
	provider := NewProvider(ModeTypeCheck, true, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, provider.Close()) })
	provider.packagesLoad = rebuildPackagesLoad(opts)
	oracleStart := time.Now()
	program, e := provider.loadCompilerProgram(context.Background(), opts.Root, nil, "./...")
	require.NoError(t, e)
	covered := map[string]bool{}
	coverage := []map[string]any{}
	loadErrors := []map[string]any{}
	for _, pkg := range program.raw {
		coverage = append(coverage, map[string]any{"id": pkg.ID, "path": pkg.PkgPath, "go_files": pkg.GoFiles, "compiled_files": pkg.CompiledGoFiles, "types_info": pkg.TypesInfo != nil, "ill_typed": pkg.IllTyped})
		for _, file := range pkg.CompiledGoFiles {
			if rel := relativePath(file, opts.Root); rel != "" && pkg.TypesInfo != nil {
				covered[rel] = true
			}
		}
		for _, x := range pkg.Errors {
			loadErrors = append(loadErrors, map[string]any{"package": pkg.ID, "position": x.Pos, "kind": x.Kind, "message": x.Msg})
		}
	}
	require.Positive(t, program.packages)
	require.NotEmpty(t, covered)
	if opts.Harness != "" {
		require.False(t, covered[opts.Harness], "harness overlay must remove the added file from compiler input")
	}
	facts, decls, projectionStats := rebuildProject(t, program, opts.Root)
	require.NotEmpty(t, facts, "zero facts is no work")
	rebuildJSONL(t, filepath.Join(opts.Out, "compiler-facts.jsonl"), facts)
	rebuildJSON(t, filepath.Join(opts.Out, "compiler-declarations.json"), decls)
	rebuildJSON(t, filepath.Join(opts.Out, "compiler-coverage.json"), map[string]any{"packages": coverage, "covered_files": covered, "load_errors": loadErrors, "projection": projectionStats, "saved_fact_rows": len(facts)})
	saved := rebuildReadRelations(t, filepath.Join(opts.Out, "compiler-facts.jsonl"))
	require.Equal(t, len(facts), len(saved))
	oracleNS := time.Since(oracleStart).Nanoseconds()
	fmt.Printf("P0_COMPILER_FACTS_SAVED facts=%d declarations=%d covered_files=%d load_errors=%d\n", len(saved), len(decls), len(covered), len(loadErrors))
	runtime.GC()
	store, cfg, indexResult, indexNS := rebuildNativeIndex(t, opts)
	nodes, edges := store.AllNodes(), store.AllEdges()
	beforeNodes, beforeEdges := len(nodes), len(edges)
	native := rebuildClassify(t, "gortex", opts.Out, nodes, edges, decls, covered, saved)
	require.Equal(t, beforeNodes, len(store.AllNodes()))
	require.Equal(t, beforeEdges, len(store.AllEdges()))
	fmt.Printf("P0_GORTEX_COUNTS %v\n", native["counts"])
	nodes = nil
	edges = nil
	runtime.GC()
	// CodeGraph is optional: without it the run only saves a corpus's
	// compiler facts and native graph, for later saved-oracle runs.
	if opts.CodeGraph != "" {
		cgNodes, cgEdges := rebuildCodeGraph(t, opts.CodeGraph)
		cg := rebuildClassify(t, "codegraph", opts.Out, cgNodes, cgEdges, decls, covered, rebuildReadRelations(t, filepath.Join(opts.Out, "compiler-facts.jsonl")))
		fmt.Printf("P0_CODEGRAPH_COUNTS %v\n", cg["counts"])
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	finishSampler()
	rebuildJSON(t, filepath.Join(opts.Out, "execution.json"), map[string]any{"recipe": opts, "runtime": runtime.Version(), "elapsed_ns": time.Since(started).Nanoseconds(), "oracle_ns": oracleNS, "controls_ns": controlsNS, "forced_gc_calls": 2, "native_backend": "graph.New in-memory; not SQLite timing evidence", "native_index_ns": indexNS, "native_index_result": indexResult, "native_index_config": cfg, "semantic_manager": false, "resolver_lsp_helper": false, "scip": false, "embedder": false, "memory_before": before, "memory_after": after, "peak_heap_alloc_sampled": peakHeap, "heap_sample_count": samples, "heap_sampler_ns": sampleNS, "os_memory": platform.ReadProcessMemory(), "pebble_cache_memtables": "not applicable: native in-memory graph", "native_graph_unchanged_by_comparison": true})
}

// rebuildNativeIndex indexes Root into a fresh in-memory graph (the existing
// native heap route, not the SQLite scorecard) with the native index config;
// no semantic manager, LSP helper, SCIP provider or embedder is installed.
// It refuses an empty graph or one holding the harness file, and writes
// gortex-nodes.jsonl and gortex-edges.jsonl to Out.
func rebuildNativeIndex(t *testing.T, opts rebuildOptions) (*graph.Graph, config.IndexConfig, *indexer.IndexResult, int64) {
	t.Helper()
	store := graph.New()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Exclude = rebuildIndexExcludes(opts.Harness)
	idx := indexer.New(store, reg, cfg, zap.NewNop())
	idx.SetRootPath(opts.Root)
	require.Nil(t, idx.SemanticManager())
	indexStart := time.Now()
	indexResult, e := idx.IndexCtx(context.Background(), opts.Root)
	require.NoError(t, e)
	indexNS := time.Since(indexStart).Nanoseconds()
	nodes, edges := store.AllNodes(), store.AllEdges()
	require.NotEmpty(t, nodes)
	require.NotEmpty(t, edges)
	for _, n := range nodes {
		if opts.Harness != "" {
			require.NotEqual(t, opts.Harness, n.FilePath)
		}
	}
	rebuildJSONL(t, filepath.Join(opts.Out, "gortex-nodes.jsonl"), nodes)
	rebuildJSONL(t, filepath.Join(opts.Out, "gortex-edges.jsonl"), edges)
	return store, cfg, indexResult, indexNS
}

// rebuildIndexOnlyRun is the IndexOnly recipe: the native graph and
// execution.json, with no Go program, compiler oracle or controls.
func rebuildIndexOnlyRun(t *testing.T, opts rebuildOptions) {
	t.Helper()
	started := time.Now()
	store, cfg, indexResult, indexNS := rebuildNativeIndex(t, opts)
	rebuildJSON(t, filepath.Join(opts.Out, "execution.json"), map[string]any{"recipe": opts, "input_commit": opts.InputCommit, "runtime": runtime.Version(), "elapsed_ns": time.Since(started).Nanoseconds(), "native_backend": "graph.New in-memory; not SQLite timing evidence", "native_index_ns": indexNS, "native_index_result": indexResult, "native_index_config": cfg, "nodes": store.NodeCount(), "edges": store.EdgeCount()})
	fmt.Printf("P0_INDEX_ONLY input_commit=%s nodes=%d edges=%d index_ns=%d\n", opts.InputCommit, store.NodeCount(), store.EdgeCount(), indexNS)
}

// rebuildSavedOracleRun is the measurement with the compiler side read from a
// saved measurement directory (compiler-facts.jsonl, compiler-declarations.json
// and the covered files of compiler-coverage.json) instead of running the
// compiler oracle, and without the CodeGraph comparison. Indexing and
// classification are the same steps as the full run. It also counts the
// unresolved:: edges the Go extractor emits for the indexed Go files.
func rebuildSavedOracleRun(t *testing.T, opts rebuildOptions, controls map[string]any, controlsNS int64, started time.Time, before runtime.MemStats, finishSampler func(), peakHeap *uint64, samples, sampleNS *int64) {
	t.Helper()
	saved := rebuildReadRelations(t, filepath.Join(opts.SavedOracle, "compiler-facts.jsonl"))
	require.NotEmpty(t, saved, "zero facts is no work")
	var decls []rebuildDeclaration
	data, e := os.ReadFile(filepath.Join(opts.SavedOracle, "compiler-declarations.json"))
	require.NoError(t, e)
	require.NoError(t, json.Unmarshal(data, &decls))
	receivers, e := rebuildSavedReceiverKinds(opts.Root, decls)
	require.NoError(t, e)
	fmt.Printf("P0_SAVED_RECEIVERS as_param=%d\n", receivers)
	results, e := rebuildSavedResultKinds(opts.Root, decls)
	require.NoError(t, e)
	fmt.Printf("P0_SAVED_RESULTS as_param=%d\n", results)
	var coverage struct {
		Covered  map[string]bool          `json:"covered_files"`
		Packages []rebuildCoveragePackage `json:"packages"`
	}
	data, e = os.ReadFile(filepath.Join(opts.SavedOracle, "compiler-coverage.json"))
	require.NoError(t, e)
	require.NoError(t, json.Unmarshal(data, &coverage))
	covered := coverage.Covered
	require.NotEmpty(t, covered)
	// Checked before the costly phases, so a coverage file the samples
	// cannot use fails the run at once.
	samplePackages, e := rebuildCoverageScope(coverage.Packages, rebuildProviderTests(opts))
	require.NoError(t, e)
	data = nil
	fmt.Printf("P0_SAVED_ORACLE facts=%d declarations=%d covered_files=%d\n", len(saved), len(decls), len(covered))
	runtime.GC()
	store := graph.New()
	cfg := config.Default().Index
	cfg.Exclude = rebuildIndexExcludes(opts.Harness)
	var indexResult any
	var indexNS int64
	var nodes []*graph.Node
	var edges []*graph.Edge
	if opts.SavedGraph != "" {
		nodes = rebuildReadJSONL[graph.Node](t, filepath.Join(opts.SavedGraph, "gortex-nodes.jsonl"))
		edges = rebuildReadJSONL[graph.Edge](t, filepath.Join(opts.SavedGraph, "gortex-edges.jsonl"))
		fmt.Printf("P0_SAVED_GRAPH nodes=%d edges=%d\n", len(nodes), len(edges))
	} else {
		store, cfg, indexResult, indexNS = rebuildNativeIndex(t, opts)
		nodes, edges = store.AllNodes(), store.AllEdges()
	}
	require.NotEmpty(t, nodes)
	require.NotEmpty(t, edges)
	goFiles := map[string]bool{}
	for _, n := range nodes {
		if opts.Harness != "" {
			require.NotEqual(t, opts.Harness, n.FilePath)
		}
		if strings.HasSuffix(n.FilePath, ".go") {
			goFiles[n.FilePath] = true
		}
	}
	beforeNodes, beforeEdges := len(nodes), len(edges)
	native := rebuildClassify(t, "gortex", opts.Out, nodes, edges, decls, covered, saved)
	if opts.SavedGraph == "" {
		require.Equal(t, beforeNodes, len(store.AllNodes()))
		require.Equal(t, beforeEdges, len(store.AllEdges()))
	}
	fmt.Printf("P0_GORTEX_COUNTS %v\n", native["counts"])
	// Second view: a read that lands on a local or parameter node is a use
	// of that local, which the compiler projection records as a reference.
	// Count those reads as references too (the plain view measures only
	// EdgeReferences), so binding a read to its local is not lost from view.
	byKind := map[string]graph.NodeKind{}
	for _, n := range nodes {
		byKind[n.ID] = n.Kind
	}
	localReads := make([]*graph.Edge, 0, len(edges))
	relabeled := 0
	for _, e := range edges {
		if e.Kind == graph.EdgeReads {
			if k := byKind[e.To]; k == graph.KindLocal || k == graph.KindParam {
				c := *e
				c.Kind = graph.EdgeReferences
				localReads = append(localReads, &c)
				relabeled++
				continue
			}
		}
		localReads = append(localReads, e)
	}
	withLocals := rebuildClassify(t, "gortex-localreads", opts.Out, nodes, localReads, decls, covered, saved)
	fmt.Printf("P0_GORTEX_LOCALREADS_COUNTS relabeled=%d %v\n", relabeled, withLocals["counts"])
	localReads = nil
	// Third view: the edge kinds find_usages returns (rebuildUsageEdges).
	usage := rebuildClassify(t, "gortex-usage", opts.Out, nodes, rebuildUsageEdges(edges), decls, covered, saved)
	fmt.Printf("P0_GORTEX_USAGE_RATES %v split=%v references:non_callable_source=%d\n", usage["rates"], usage["references_split"], usage["graph_rows_outside_projection_scope"].(map[string]int)["references:non_callable_source"])
	if want := opts.ExpectUsageReferences; want != nil {
		got := rebuildRateOf(usage["counts"].(map[graph.EdgeKind]rebuildCounts)[graph.EdgeReferences])
		exp := rebuildRateOf(*want)
		require.InDelta(t, exp.Precision, got.Precision, rebuildUsageTolerance, "find_usages reference precision vs ExpectUsageReferences")
		require.InDelta(t, exp.Recall, got.Recall, rebuildUsageTolerance, "find_usages reference recall vs ExpectUsageReferences")
	}
	nodes, edges, byKind = nil, nil, nil
	runtime.GC()
	var providerRun map[string]any
	if opts.Provider {
		provider := NewProvider(ModeTypeCheck, rebuildProviderTests(opts), zap.NewNop())
		t.Cleanup(func() { require.NoError(t, provider.Close()) })
		var loaded []rebuildLoadedPackage
		provider.packagesLoad = rebuildRecordLoads(rebuildPackagesLoad(opts), &loaded)
		var copyNodes []*graph.Node
		var copyEdges []*graph.Edge
		if opts.ProviderRepeat {
			copyNodes, copyEdges = rebuildCopyGraph(store)
		}
		providerCovered, providerFacts := rebuildProviderScope(covered, saved, rebuildProviderTests(opts))
		providerRun = rebuildProviderRun(t, provider, opts, store, decls, providerCovered, providerFacts)
		if opts.FallbackCounts {
			providerRun["fallback"] = rebuildFallback(store, opts.Root, provider.Name(), loaded)
		}
		if opts.EditProbe {
			// A fresh provider, as for the samples below.
			editor := NewProvider(ModeTypeCheck, rebuildProviderTests(opts), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, editor.Close()) })
			editor.packagesLoad = rebuildPackagesLoad(opts)
			providerRun["edit_probe"] = rebuildEditProbe(t, editor, store, opts.Root, loaded)
		}
		if opts.ProviderRepeat {
			first := rebuildProviderEdgeSet(store.AllEdges(), provider.Name())
			store = nil
			runtime.GC()
			providerRun["repeat"] = rebuildProviderRepeat(t, opts, copyNodes, copyEdges, first)
		}
		store = nil
		runtime.GC()
		// A fresh provider, so no cache warmed by the full pass serves a sample.
		sampler := NewProvider(ModeTypeCheck, rebuildProviderTests(opts), zap.NewNop())
		t.Cleanup(func() { require.NoError(t, sampler.Close()) })
		sampler.packagesLoad = rebuildPackagesLoad(opts)
		providerRun["package_samples"] = rebuildPackageSamples(t, sampler, opts.Root, samplePackages)
		rebuildJSON(t, filepath.Join(opts.Out, "provider.json"), providerRun)
	}
	// The global linker's requests: unresolved:: targets the Go extractor
	// emits, by edge kind, over every indexed Go file. local_scope counts
	// the bind outcome the extractor recorded on reads of locals.
	unresolved, localScope := map[string]int{}, map[string]int{}
	extractor := languages.NewGoExtractor()
	files := 0
	if opts.SavedGraph != "" {
		goFiles = nil // the extractor in this binary did not build the saved graph
	}
	for file := range goFiles {
		src, e := os.ReadFile(filepath.Join(opts.Root, filepath.FromSlash(file)))
		require.NoError(t, e)
		res, e := extractor.Extract(file, src)
		require.NoError(t, e)
		files++
		for _, edge := range res.Edges {
			if v, ok := edge.Meta["local_scope"].(string); ok {
				localScope[v]++
			}
			if strings.HasPrefix(edge.To, "unresolved::") {
				unresolved[string(edge.Kind)]++
				unresolved["all"]++
			}
		}
	}
	rebuildJSON(t, filepath.Join(opts.Out, "extractor-unresolved.json"), map[string]any{"go_files": files, "unresolved_edges_by_kind": unresolved, "local_scope": localScope})
	fmt.Printf("P0_EXTRACTOR_UNRESOLVED files=%d %v\n", files, unresolved)
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	finishSampler()
	rebuildJSON(t, filepath.Join(opts.Out, "execution.json"), map[string]any{"recipe": opts, "runtime": runtime.Version(), "elapsed_ns": time.Since(started).Nanoseconds(), "controls": controls, "controls_ns": controlsNS, "saved_oracle": opts.SavedOracle, "native_backend": "graph.New in-memory; not SQLite timing evidence", "native_index_ns": indexNS, "native_index_result": indexResult, "native_index_config": cfg, "semantic_manager": false, "memory_before": before, "memory_after": after, "peak_heap_alloc_sampled": *peakHeap, "heap_sample_count": *samples, "heap_sampler_ns": *sampleNS, "os_memory": platform.ReadProcessMemory(), "provider_run": providerRun != nil})
}
