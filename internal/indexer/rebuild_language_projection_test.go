package indexer

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

func TestRebuildNativeLanguageProjection(t *testing.T) {
	t.Run("exact_export_intake", rebuildProjectionExactExportIntake)
	t.Run("cold_graph_capture_replay", func(t *testing.T) {
		t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
		t.Setenv("GORTEX_STREAMING_FLUSH", "0")
		t.Setenv("GORTEX_PARSER_ISOLATION", "0")
		const cPath, goPath = "src/main.c", "p/control.go"
		const textPath, textBody = "notes.txt", "Native stream receipt.\n"
		const textDocID = textPath + "::doc:section-1"
		const caller, target, spec = "app/main.ts", "shared/x.ts", "@lib/x"
		const aliasConfig = `{"compilerOptions":{"paths":{"@lib/*":["missing/*","shared/*"]}}}`
		const badGo, inlineGo = "malformed.go", "inline.go"
		const admittedFiles = 10
		require.Nil(t, contracts.ParseTreeForLang("go", []byte{}), "the helper provides no lease for empty input")
		const maxNodes, maxEdges = 1024, 4096
		const routePath, constantID = "routes.go", "constant.go::Route"
		const goMod = "module example.com/app\n\ngo 1.22\n\nrequire example.com/dependency v1.2.3\n"
		const depID = "dep::example.com/dependency"
		// Keep the T149 C/Go bytes and the T158 sidecar witnesses.
		sources := map[string]string{
			cPath: `void c_leaf(void) {}
void c_entry(void) {
    c_leaf();
}
`,
			goPath: `package p
func goLeaf() {}
func goEntry() {
    goLeaf()
}
`,
			caller:        "// Import sites\nimport \"@lib/x\"\nimport \"../shared/x\"\n",
			target:        "export function chosen() {}\n",
			"clone.go":    cloneRepoSource,
			"constant.go": "package fixture\n\nconst Route = \"/api/items\"\n",
			routePath:     "package fixture\n\nfunc setup(r Router) { r.GET(Route, handler) }\nfunc handler() {}\n",
			badGo:         "package fixture\n\nfunc recovered() {}\n\n@@@ <<<<<\n", // the pinned Go syntax-health control
			inlineGo:      "package fixture\n\nfunc bind(r Router) { r.GET(\"/ast-replay\", serve) }\nfunc serve() {}\n",
		}
		root := t.TempDir()
		for path, src := range sources {
			abs := filepath.Join(root, path)
			require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
			writeFile(t, abs, src)
		}
		require.Len(t, sources, admittedFiles-1)
		writeFile(t, filepath.Join(root, "tsconfig.json"), aliasConfig)
		aliasTree := rebuildFixtureAliasTree(maps.Clone(sources))
		aliasTree["tsconfig.json"] = aliasConfig
		aliases := tsalias.LoadTree(aliasTree)
		require.Len(t, aliases.Maps(), 1)
		textAbs := filepath.Join(root, textPath)
		writeFile(t, textAbs, textBody)
		writeFile(t, filepath.Join(root, "go.mod"), goMod)
		textInfo, err := os.Stat(textAbs)
		require.NoError(t, err)
		textMtime := textInfo.ModTime().UnixNano()
		require.Positive(t, textMtime)
		textDefines := graph.Edge{From: textPath, To: textDocID, Kind: graph.EdgeDefines, FilePath: textPath, Line: 1}

		cPending := graph.Edge{From: cPath + "::c_entry", To: "unresolved::c_leaf", Kind: graph.EdgeCalls, FilePath: cPath, Line: 3}
		cOld := graph.EdgeIdentityFor(&cPending)
		wantC := cPending
		wantC.To, wantC.Origin, wantC.Confidence = cPath+"::c_leaf", graph.OriginASTResolved, 0.9
		cBound := graph.EdgeIdentityFor(&wantC)
		goOld := graph.EdgeIdentity{From: goPath + "::goEntry", To: "unresolved::goLeaf", Kind: graph.EdgeCalls, FilePath: goPath, Line: 4}
		goBound := goOld
		goBound.To = goPath + "::goLeaf"
		// The predeclared selected family is all Imports in this fixture.
		// Both recording sites and endpoints must come from the admitted TS files.
		pendingImports := []*graph.Edge{
			{From: caller, To: "unresolved::import::" + spec, Kind: graph.EdgeImports, FilePath: caller, Line: 2},
			{From: caller, To: "unresolved::import::../shared/x", Kind: graph.EdgeImports, FilePath: caller, Line: 3},
		}
		var wantImports []*graph.Edge
		for _, raw := range pendingImports {
			bound := *raw
			bound.To = target
			wantImports = append(wantImports, &bound)
		}
		type aliasProbe struct {
			path  string
			found bool
		}
		type aliasLookup struct {
			file, spec, stem string
			probes           []aliasProbe
		}
		var fullLookups []aliasLookup
		var fullImports []*graph.Edge
		var beforeC *graph.Edge
		cfg := config.Default().Index
		cfg.Workers = 1

		type input struct {
			lang, dispatch string
			size, mtime    int64
			digest         [32]byte
		}
		type receipt struct {
			input     input
			facts     *parser.ExtractionResult // original extraction facts; its tree is transferred below
			frozen    *parser.ExtractionResult // independent typed facts; no tree
			locations []string                 // original Go AST error locations
		}
		captured := make(map[string]receipt)
		defer func() {
			for _, r := range captured {
				r.facts.ReleaseTree()
			}
		}()
		type sidecars struct {
			files     map[string]graph.FileMetaRow
			clones    []graph.CloneCorpusRow
			constants graph.ConstantValueProjection
		}
		readSidecars := func(g *graph.Graph) sidecars {
			t.Helper()
			rows, err := g.FileMetasForRepo("")
			require.NoError(t, err)
			require.Len(t, rows, len(sources))
			files := make(map[string]graph.FileMetaRow)
			for _, row := range rows {
				src, ok := sources[row.FilePath]
				require.True(t, ok, row.FilePath)
				require.NotContains(t, files, row.FilePath)
				require.Equal(t, contentHashForSource([]byte(src)), row.ContentHash)
				require.Equal(t, len(src), row.Size)
				require.Positive(t, row.NodeCount)
				if row.FilePath == badGo {
					locations := captured[badGo].locations
					require.NotEmpty(t, locations)
					want, err := json.Marshal(locations)
					require.NoError(t, err)
					require.Equal(t, string(want), row.Errors)
				} else {
					require.Empty(t, row.Errors)
				}
				files[row.FilePath] = row
			}
			clones, err := g.CloneCorpusPage("", "", g.NodeCount()+1)
			require.NoError(t, err)
			var ids []string
			for _, r := range captured {
				for _, cv := range r.frozen.ConstValues {
					ids = append(ids, cv.NodeID)
				}
			}
			constants, err := g.ReadConstantValueProjectionContext(t.Context(), ids, nil)
			require.NoError(t, err)
			require.Equal(t, map[string]graph.ScopedConstantValueRow{
				constantID: {ConstantValueRow: graph.ConstantValueRow{NodeID: constantID, FilePath: "constant.go", Value: "/api/items"}},
			}, constants.Rows)
			return sidecars{files, clones, constants}
		}
		checkText := func(g *graph.Graph, edges map[graph.EdgeIdentity]*graph.Edge) {
			t.Helper()
			doc := g.GetNode(textDocID)
			require.NotNil(t, doc)
			require.Equal(t, graph.KindDoc, doc.Kind)
			require.Equal(t, textPath, doc.FilePath)
			require.Equal(t, "text", doc.Language)
			require.Equal(t, strings.TrimSpace(textBody), doc.Meta["section_text"])
			require.Equal(t, &textDefines, edges[graph.EdgeIdentityFor(&textDefines)])
		}
		rows := func(g *graph.Graph) map[graph.EdgeIdentity]*graph.Edge {
			t.Helper()
			require.LessOrEqual(t, g.NodeCount(), maxNodes)
			require.LessOrEqual(t, g.EdgeCount(), maxEdges)
			out := make(map[graph.EdgeIdentity]*graph.Edge)
			for _, e := range g.AllEdges() {
				key := graph.EdgeIdentityFor(e)
				require.NotContains(t, out, key)
				out[key] = e
			}
			require.Len(t, out, g.EdgeCount())
			return out
		}

		var fullGraph *graph.Graph
		var fullOrder []string
		var fullPrelink *parser.ExtractionResult
		var fullSidecars sidecars
		var fullProvider, fullInline contracts.Contract
		var fullMtimes map[string]int64
		counts := make(map[string]map[string]int)
		for _, arm := range []string{"full", "suppressed", "mismatched_stream"} {
			if arm == "mismatched_stream" {
				// Preserve size and exact walk mtime so only the payload can refuse it.
				writeFile(t, textAbs, "X"+textBody[1:])
				require.NoError(t, os.Chtimes(textAbs, textInfo.ModTime(), textInfo.ModTime()))
				changed, err := os.Stat(textAbs)
				require.NoError(t, err)
				require.Equal(t, textInfo.Size(), changed.Size())
				require.Equal(t, textMtime, changed.ModTime().UnixNano())
			}
			g := graph.New()
			require.Zero(t, g.NodeCount())
			require.Zero(t, g.EdgeCount())
			reg := parser.NewRegistry()
			reg.Register(languages.NewCExtractor())
			reg.Register(languages.NewGoExtractor())
			reg.Register(languages.NewTextExtractor())
			reg.Register(languages.NewTypeScriptExtractor())
			idx := New(g, reg, cfg, zap.NewNop())
			t.Cleanup(idx.Close)
			idx.SetSemanticManager(nil)
			idx.SetResolverLSPHelper(nil)
			require.Nil(t, idx.SemanticManager())
			require.Nil(t, idx.resolver.LSPHelper())
			require.Nil(t, idx.embedder)
			if arm == "suppressed" {
				idx.resolver.RebuildProjectionEvidenceSkip = &cOld
			}
			var aliasMu sync.Mutex
			var lookups []aliasLookup
			idx.resolver.SetPathAliasResolver(func(file, spec string) string {
				lookup := aliasLookup{file: file, spec: spec}
				lookup.stem = resolveTSPathAliasObserved(aliases, "", file, spec, func(path string, found bool) {
					lookup.probes = append(lookup.probes, aliasProbe{path, found})
				})
				aliasMu.Lock()
				lookups = append(lookups, lookup)
				aliasMu.Unlock()
				return lookup.stem
			})
			var order []string
			actual := make(map[string]int)
			counts[arm] = actual
			issued := make(map[string]*parser.ExtractionResult)
			rebuilt := make(map[string]bool)
			var lastTree *parser.ParseTree
			issue := func(path string, in input, src []byte, extract func() (*parser.ExtractionResult, error)) (*parser.ExtractionResult, error) {
				if lastTree != nil && lastTree.Tree() != nil {
					return nil, fmt.Errorf("native loop still holds the previous AST lease before %s", path)
				}
				lastTree = nil
				if issued[path] != nil || in.mtime <= 0 {
					return nil, fmt.Errorf("duplicate or unversioned extraction: %s (%s)", path, in.dispatch)
				}
				r, exists := captured[path]
				if arm == "full" {
					actual[path]++
					facts, err := extract()
					if err != nil || facts == nil || (in.dispatch == "bytes" &&
						(!facts.ParseChecked || (facts.ParseErrors > 0) != (path == badGo) || !shouldRecordNativeParsePressure(facts))) {
						facts.ReleaseTree()
						return nil, fmt.Errorf("expected native extraction for %s (%s): %v", path, in.dispatch, err)
					}
					r = receipt{input: in, facts: facts}
					captured[path] = r // Own the native reference even if a copy is refused.
					r.frozen, err = copyRebuildFixtureFacts(facts)
					if err != nil {
						return nil, err
					}
					r.locations = facts.Tree.ParseErrorLocations()
					captured[path] = r
				} else if !exists || r.input != in {
					return nil, fmt.Errorf("extraction receipt mismatch: %s (%s)", path, in.dispatch)
				}
				copy, err := copyRebuildFixtureFacts(r.frozen)
				if err != nil {
					return nil, err
				}
				if !reflect.DeepEqual(copy, r.frozen) {
					return nil, fmt.Errorf("typed extraction facts changed before handing off %s", path)
				}
				tree := r.facts.Tree
				if arm != "full" && in.lang == "go" {
					// src already matched the full arm's transformed bytes and
					// receipt identity. Replay only the AST, not extraction.
					tree = contracts.ParseTreeForLang(in.lang, src)
					rebuilt[path] = true
				}
				if (tree != nil) != (in.lang == "go") || (tree != nil &&
					(tree.Tree() == nil || tree.Lang() != in.lang || !bytes.Equal(tree.Source(), src))) {
					if arm != "full" {
						tree.Release()
					}
					return nil, fmt.Errorf("invalid native tree ownership for %s", path)
				}
				if tree != nil {
					checked, count := parser.ParseErrorVerdict(tree.Tree().RootNode())
					if checked != copy.ParseChecked || count != copy.ParseErrors || !slices.Equal(tree.ParseErrorLocations(), r.locations) {
						if arm != "full" {
							tree.Release()
						}
						return nil, fmt.Errorf("native tree syntax receipt mismatch: %s", path)
					}
				}
				// Transfer the only lease to the real per-file loop in both arms.
				r.facts.Tree = nil
				copy.Tree, lastTree = tree, tree
				issued[path] = copy
				order = append(order, path)
				return copy, nil
			}
			idx.rebuildEvidenceByte = func(path, lang string, mtime int64, src []byte, extract func() (*parser.ExtractionResult, bool, error)) (*parser.ExtractionResult, bool, error) {
				wantLang := "go"
				switch path {
				case cPath:
					wantLang = "c"
				case caller, target:
					wantLang = "typescript"
				}
				if want, ok := sources[path]; !ok || string(src) != want || lang != wantLang {
					return nil, false, fmt.Errorf("unexpected or changed byte input: %s (%s)", path, lang)
				}
				in := input{lang: lang, dispatch: "bytes", size: int64(len(src)), mtime: mtime, digest: sha256.Sum256(src)}
				facts, err := issue(path, in, src, func() (*parser.ExtractionResult, error) {
					facts, skipped, err := extract()
					if skipped && err == nil {
						err = fmt.Errorf("unexpected extraction skip")
					}
					return facts, err
				})
				return facts, false, err
			}
			idx.rebuildEvidenceStream = func(path string, wf walkedFile, digest [32]byte, extract func() (*parser.ExtractionResult, error)) (*parser.ExtractionResult, error) {
				if path != textPath || wf.lang != "text" || wf.size != int64(len(textBody)) || wf.mtimeNano != textMtime {
					return nil, fmt.Errorf("unexpected stream input: %s (%s)", path, wf.lang)
				}
				if arm == "full" && digest != sha256.Sum256([]byte(textBody)) {
					return nil, fmt.Errorf("unexpected full stream payload: %s", path)
				}
				in := input{lang: wf.lang, dispatch: "streaming", size: wf.size, mtime: wf.mtimeNano, digest: digest}
				return issue(path, in, nil, extract)
			}
			visits := 0
			idx.rebuildEvidencePrelink = func(contractReg *contracts.Registry) error {
				visits++
				require.Same(t, g, idx.graph)
				require.Len(t, order, admittedFiles)
				require.Len(t, captured, admittedFiles)
				rawText := captured[textPath].frozen
				require.NotNil(t, rawText)
				require.Len(t, rawText.Nodes, 2)
				require.Equal(t, graph.KindFile, rawText.Nodes[0].Kind)
				require.Equal(t, graph.KindDoc, rawText.Nodes[1].Kind)
				require.Equal(t, []*graph.Edge{&textDefines}, rawText.Edges)
				for path, copy := range issued {
					r := captured[path]
					require.Equal(t, 1, counts["full"][path], path)
					require.Nil(t, copy.Tree, "the native loop must release its lease: %s", path)
					require.Nil(t, r.facts.Tree, "receipt must not retain the original lease: %s", path)
					require.Equal(t, arm == "suppressed" && r.input.lang == "go", rebuilt[path], path)
					check, err := copyRebuildFixtureFacts(r.facts)
					require.NoError(t, err)
					require.Equal(t, r.frozen, check, "captured facts changed: %s", path)
				}
				preEdges := rows(g)
				checkText(g, preEdges)
				require.Equal(t, &cPending, preEdges[cOld])
				require.NotContains(t, preEdges, cBound)
				require.ElementsMatch(t, pendingImports, slices.Collect(g.EdgesByKind(graph.EdgeImports)))
				for _, path := range []string{caller, target} {
					require.Equal(t, "typescript", captured[path].input.lang)
					n := g.GetNode(path)
					require.NotNil(t, n, path)
					require.Equal(t, graph.KindFile, n.Kind)
					require.Equal(t, "typescript", n.Language)
				}
				require.Contains(t, preEdges, goOld)
				require.NotContains(t, preEdges, goBound)
				require.Nil(t, g.GetNode(depID))
				census := idx.coldManifestsForRegistry(contractReg)
				require.NotNil(t, census)
				manifest := census.manifests["go.mod"]
				require.NotNil(t, manifest)
				require.NoError(t, manifest.err)
				require.Equal(t, goMod, string(manifest.source))
				require.False(t, manifest.dependencyDone)
				providers := make(map[string]contracts.Contract)
				allContracts := contractReg.ByRepo("")
				require.Len(t, allContracts, 2)
				for _, c := range allContracts {
					require.NotContains(t, providers, c.FilePath)
					providers[c.FilePath] = c
				}
				provider := providers[routePath]
				require.Equal(t, contracts.ContractHTTP, provider.Type)
				require.Equal(t, contracts.RoleProvider, provider.Role)
				require.Equal(t, routePath, provider.FilePath)
				require.Equal(t, "/api/items", provider.Meta["path"])
				// The literal route never queries the constants store, so this
				// cache entry is from the inline AST consumer, not its reparse.
				inline := idx.contractCache[inlineGo]
				require.NotNil(t, inline)
				require.Equal(t, captured[inlineGo].input.mtime, inline.mtimeNano)
				require.Len(t, inline.contracts, 1)
				direct := inline.contracts[0]
				require.Equal(t, contracts.ContractHTTP, direct.Type)
				require.Equal(t, contracts.RoleProvider, direct.Role)
				require.Equal(t, "/ast-replay", direct.Meta["path"])
				require.Equal(t, direct, providers[inlineGo])
				payload := &parser.ExtractionResult{Nodes: g.AllNodes(), Edges: g.AllEdges()}
				require.Len(t, payload.Nodes, g.NodeCount())
				if arm == "full" {
					var err error
					pending := *preEdges[cOld]
					beforeC = &pending // retain the whole old row before native mutation
					fullPrelink, err = copyRebuildFixtureFacts(payload)
					require.NoError(t, err)
					fullProvider = provider
					fullProvider.Meta, err = copyRebuildFixtureMeta(provider.Meta)
					require.NoError(t, err)
					fullInline = direct
					fullInline.Meta, err = copyRebuildFixtureMeta(direct.Meta)
					require.NoError(t, err)
					fullOrder = slices.Clone(order)
					fullSidecars = readSidecars(g)
				} else {
					require.Equal(t, fullOrder, order, "native parse arrival order")
					require.ElementsMatch(t, fullPrelink.Nodes, payload.Nodes)
					require.ElementsMatch(t, fullPrelink.Edges, payload.Edges)
					require.Equal(t, fullProvider, provider)
					require.Equal(t, fullInline, direct)
					require.Equal(t, fullSidecars, readSidecars(g))
				}
				return nil
			}
			result, err := idx.IndexCtx(t.Context(), root)
			if lastTree != nil {
				require.Nil(t, lastTree.Tree(), "last handed-off AST lease in %s", arm)
			}
			if arm == "mismatched_stream" {
				require.ErrorContains(t, err, "extraction receipt mismatch: notes.txt (streaming)")
				require.Zero(t, visits, "must not reach prelink or native resolution")
				require.Empty(t, actual)
				require.NotContains(t, issued, textPath)
				require.Nil(t, g.GetNode(textDocID))
				require.Nil(t, g.GetNode(depID))
				t.Logf("mismatched stream refused before prelink: %v", err)
				continue
			}
			require.NoError(t, err, arm)
			require.Equal(t, 1, visits, arm)
			require.Len(t, issued, admittedFiles, arm)
			// Native FileCount is incremented only on the byte path. The
			// stream's successful admission is witnessed by its rows and mtime.
			require.Equal(t, len(sources), result.FileCount, arm)
			require.Empty(t, result.Errors, arm)
			require.Empty(t, result.FailedFiles, arm)
			require.Zero(t, result.SkippedFiles, arm)
			require.Same(t, g, idx.graph)
			require.NotNil(t, g.GetNode(depID), arm)
			mtimes := idx.publishFileMtimes()
			require.Equal(t, textMtime, mtimes[textPath], arm)
			for path, r := range captured {
				require.Equal(t, r.input.mtime, mtimes[path], path)
			}
			settled := rows(g)
			checkText(g, settled)
			if arm == "full" {
				require.Equal(t, &wantC, settled[cBound])
				require.NotContains(t, settled, cOld)
			} else {
				require.Equal(t, beforeC, settled[cOld], "suppression must retain the exact prelink old row")
				require.NotContains(t, settled, cBound)
			}
			var ordered []*graph.Edge
			for _, edge := range g.GetOutEdges(caller) {
				if edge.Kind == graph.EdgeImports {
					ordered = append(ordered, edge)
				}
			}
			// Check membership over the entire family, then compare the actual
			// ordered caller adjacency without normalizing either arm's order.
			require.ElementsMatch(t, wantImports, slices.Collect(g.EdgesByKind(graph.EdgeImports)))
			require.ElementsMatch(t, wantImports, ordered)
			require.NotEmpty(t, lookups, "the selected alias must consult the frozen tree")
			for _, lookup := range lookups {
				require.Equal(t, caller, lookup.file)
				require.Equal(t, spec, lookup.spec)
				require.Equal(t, "shared/x", lookup.stem)
				require.GreaterOrEqual(t, len(lookup.probes), 3)
				require.Equal(t, aliasProbe{"missing/x", false}, lookup.probes[0])
				for _, probe := range lookup.probes[:len(lookup.probes)-1] {
					require.False(t, probe.found, probe.path)
				}
				require.Equal(t, aliasProbe{target, true}, lookup.probes[len(lookup.probes)-1])
			}
			if arm == "full" {
				fullImports, fullLookups = ordered, lookups
				fullGraph = g
				fullMtimes = mtimes
				continue
			}
			require.Empty(t, actual, "replay must never invoke native core extraction")
			require.Equal(t, fullMtimes, mtimes)
			full, suppressed := rows(fullGraph), settled
			require.ElementsMatch(t, fullGraph.AllNodes(), g.AllNodes())
			require.Equal(t, fullLookups, lookups)
			require.Equal(t, fullImports, ordered, "full vs suppressed selected Imports order and payload")
			require.NotContains(t, full, goOld)
			require.NotNil(t, full[goBound])
			require.Equal(t, graph.OriginASTResolved, full[goBound].Origin)
			require.Equal(t, full[goBound], suppressed[goBound])
			// Check both directions over the original key sets. Neither arm's
			// distinct C key is normalized, removed or compared as a common row.
			for key, edge := range full {
				if key != cBound {
					require.Equal(t, edge, suppressed[key], "full key %+v", key)
				}
			}
			for key, edge := range suppressed {
				if key != cOld {
					require.Equal(t, edge, full[key], "suppressed key %+v", key)
				}
			}
			t.Logf("settled nodes=%d full edges=%d suppressed edges=%d distinct C keys: full=%+v suppressed=%+v",
				g.NodeCount(), len(full), len(suppressed), cBound, cOld)
			for _, e := range ordered {
				t.Logf("selected Imports row: %+v", e)
			}
			t.Logf("frozen alias config sha256=%x; resolver lookups=%+v", sha256.Sum256([]byte(aliasConfig)), lookups)
			finalSidecars := readSidecars(fullGraph)
			require.NotEmpty(t, finalSidecars.clones)
			require.Equal(t, finalSidecars, readSidecars(g))
		}
		for path, src := range sources {
			body, err := os.ReadFile(filepath.Join(root, path))
			require.NoError(t, err)
			require.Equal(t, src, string(body), path)
		}
		body, err := os.ReadFile(filepath.Join(root, "go.mod"))
		require.NoError(t, err)
		require.Equal(t, goMod, string(body))
		for _, path := range fullOrder {
			r := captured[path]
			t.Logf("receipt %s %s/%s bytes=%d mtime=%d sha256=%x raw nodes=%d edges=%d constants=%d",
				path, r.input.lang, r.input.dispatch, r.input.size, r.input.mtime, r.input.digest,
				len(r.frozen.Nodes), len(r.frozen.Edges), len(r.frozen.ConstValues))
		}
		t.Logf("native core invocations by arm=%v; prelink nodes=%d edges=%d; FileMeta rows=%d clone rows=%d",
			counts, len(fullPrelink.Nodes), len(fullPrelink.Edges), len(fullSidecars.files), len(fullSidecars.clones))
	})
}

// rebuildFixtureAliasTree is an immutable miniature tree after the fixture
// binds its source and config bytes. It has no live filesystem callback.
type rebuildFixtureAliasTree map[string]string

func (tree rebuildFixtureAliasTree) Files(visit func(string)) {
	for file := range tree {
		visit(file)
	}
}

func (tree rebuildFixtureAliasTree) Read(file string) ([]byte, bool) {
	data, ok := tree[file]
	return []byte(data), ok
}

func (tree rebuildFixtureAliasTree) Exists(file string) bool {
	_, ok := tree[file]
	return ok
}

// copyRebuildFixtureFacts preserves all typed facts in native slice order.
// Tree ownership is handled separately; never copy a live ParseTree value.
func copyRebuildFixtureFacts(src *parser.ExtractionResult) (*parser.ExtractionResult, error) {
	out := *src
	out.Tree = nil
	out.Nodes, out.Edges = slices.Clone(src.Nodes), slices.Clone(src.Edges)
	out.ConstValues = slices.Clone(src.ConstValues)
	for i, n := range src.Nodes {
		if n == nil {
			continue
		}
		copy := *n
		meta, err := copyRebuildFixtureMeta(n.Meta)
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", n.ID, err)
		}
		copy.Meta = meta
		out.Nodes[i] = &copy
	}
	for i, e := range src.Edges {
		if e == nil {
			continue
		}
		copy := *e
		meta, err := copyRebuildFixtureMeta(e.Meta)
		if err != nil {
			return nil, fmt.Errorf("edge %+v: %w", graph.EdgeIdentityFor(e), err)
		}
		copy.Meta = meta
		out.Edges[i] = &copy
	}
	return &out, nil
}

// Only this fixture's typed metadata is supported. Do not flatten or silently
// alias an opaque value when extending the evidence to a different input.
func copyRebuildFixtureMeta(meta map[string]any) (map[string]any, error) {
	out := maps.Clone(meta)
	for k, v := range meta {
		switch x := v.(type) {
		case nil, string, bool, int, int64, uint32, uint64, float64:
		case []string:
			out[k] = slices.Clone(x)
		case []uint64:
			out[k] = slices.Clone(x)
		case []int:
			out[k] = slices.Clone(x)
		case []byte:
			out[k] = bytes.Clone(x)
		case []map[string]string: // Go and TS type_params
			copied := slices.Clone(x)
			for i, m := range x {
				copied[i] = maps.Clone(m)
			}
			out[k] = copied
		case []map[string]any:
			copied := slices.Clone(x)
			for i, m := range x {
				c, err := copyRebuildFixtureMeta(m)
				if err != nil {
					return nil, err
				}
				copied[i] = c
			}
			out[k] = copied
		case []any:
			copied := slices.Clone(x)
			for i, v := range x {
				m, err := copyRebuildFixtureMeta(map[string]any{"value": v})
				if err != nil {
					return nil, err
				}
				copied[i] = m["value"]
			}
			out[k] = copied
		case map[string]string:
			out[k] = maps.Clone(x)
		case map[string]any:
			nested, err := copyRebuildFixtureMeta(x)
			if err != nil {
				return nil, fmt.Errorf("metadata %q: %w", k, err)
			}
			out[k] = nested
		default:
			return nil, fmt.Errorf("unsupported fixture metadata %q (%T)", k, v)
		}
	}
	return out, nil
}

const rebuildProjectionNativeCommit = "511e5b3c87bcdad2aebbc1df98d5ca69ceb01ec5"

// These are P0 input-manifest pins and P1 source-byte roots. The manifest's
// historical root is not the supplied root of the disposable export.
var rebuildCensusPins = [...]struct {
	name, env, recipe, commit, manifestSHA, inputRoot string
}{
	{"gortex", "GORTEX", "D26-native-YAML", "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69",
		"e804ea95cb4ff842fe1c382cdfb8d8eb6271ca8ddf98c385d87f977a847d4af6", "69902705878a31d0868dc8cbaf187d34a48ccf15b929ff3032ed431c2379593e"},
	{"gh-stack", "GH_STACK", "D20-defaults", "a1b4a3d4d0bcde9ec3a78ab99b2d63af121857a9",
		"14ce89f8571e32da6a9d0f6e48210c0a6ba527f46220a1d1ec0907b8ca947570", "966d38966d9910fe0e8cdc197f7c3152d0763e3842862cbb62bda9ecabfa6d8e"},
	{"prime-agent", "PRIME_AGENT", "D20-defaults", "ae2ff905c33dbbfb5f758f66bc1c4f571e662a77",
		"d3526ebd5f68335f573c7d01e8f80a0629b78b12ba3d047ef6f020baba15db43", "362e91fbe43762a02d462298a6ac9f504568d3c5b62bc7002a5882673dc99b9f"},
}

type rebuildCensusManifest struct {
	Commit        string            `json:"commit"`
	ArchiveSHA256 string            `json:"archive_sha256"`
	FileCount     int               `json:"file_count"`
	Files         map[string]string `json:"files"`
}

type rebuildCensusFile struct {
	Path         string   `json:"path"`
	GraphKey     string   `json:"graph_key"`
	WalkLanguage string   `json:"walk_language"`
	Language     string   `json:"effective_language,omitempty"`
	Dispatch     string   `json:"dispatch"`
	Outcome      string   `json:"outcome"`
	SkipMarkers  []string `json:"skip_markers,omitempty"`
	Detail       string   `json:"detail,omitempty"`
}

func rebuildCensusPath(t *testing.T, variable string, dir bool) string {
	t.Helper()
	p := os.Getenv(variable)
	require.True(t, filepath.IsAbs(p) && filepath.Clean(p) == p, "%s must name an absolute, clean, owned path", variable)
	resolved, err := filepath.EvalSymlinks(p)
	require.NoError(t, err, variable)
	require.Equal(t, p, resolved, "%s must not traverse symlinks", variable)
	info, err := os.Lstat(p)
	require.NoError(t, err, variable)
	if dir {
		require.True(t, info.IsDir(), variable)
	} else {
		require.True(t, info.Mode().IsRegular(), variable)
	}
	return p
}

// Check the entire tree, not only files the native walker chooses to index.
// P0 exports contain regular files and precisely their ancestor directories.
func rebuildCensusExport(root string, want map[string]string) (map[string]string, string, error) {
	dirs := map[string]bool{".": true}
	for p := range want {
		if !fs.ValidPath(p) || p == "." || !filepath.IsLocal(filepath.FromSlash(p)) {
			return nil, "", fmt.Errorf("invalid P0 manifest path %q", p)
		}
		for d := filepath.Dir(filepath.FromSlash(p)); !dirs[d]; d = filepath.Dir(d) {
			dirs[d] = true
		}
	}
	seen := make(map[string]bool, len(want))
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if d.IsDir() && dirs[rel] {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if _, ok := want[rel]; !ok || !d.Type().IsRegular() {
			return fmt.Errorf("undeclared or non-regular export entry %q", rel)
		}
		seen[rel] = true
		return nil
	}); err != nil {
		return nil, "", err
	}
	observed := make(map[string]string, len(want))
	h := sha256.New()
	for _, rel := range slices.Sorted(maps.Keys(want)) {
		if !seen[rel] {
			return nil, "", fmt.Errorf("export file missing: %q", rel)
		}
		// Verify in one streaming pass, including the length prefix of the
		// pinned P1 root. Never buffer one of the large corpus streams.
		p := filepath.Join(root, filepath.FromSlash(rel))
		f, err := os.Open(p)
		if err != nil {
			return nil, "", err
		}
		before, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, "", err
		}
		if !before.Mode().IsRegular() {
			_ = f.Close()
			return nil, "", fmt.Errorf("nonregular export %s", rel)
		}
		fmt.Fprintf(h, "%d:%s:%d:", len(rel), rel, before.Size())
		fileHash := sha256.New()
		n, readErr := io.Copy(io.MultiWriter(h, fileHash), f)
		after, statErr := f.Stat()
		closeErr := f.Close()
		if err := errors.Join(readErr, statErr, closeErr); err != nil {
			return nil, "", err
		}
		named, err := os.Lstat(p)
		if err != nil {
			return nil, "", err
		}
		if n != before.Size() || !os.SameFile(before, after) || !os.SameFile(after, named) || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
			return nil, "", fmt.Errorf("export changed during verification %s", rel)
		}
		got := fmt.Sprintf("%x", fileHash.Sum(nil))
		if got != want[rel] {
			return nil, "", fmt.Errorf("export SHA-256 for %q: got %s, want %s", rel, got, want[rel])
		}
		observed[rel] = got
	}
	return observed, fmt.Sprintf("%x", h.Sum(nil)), nil
}

func rebuildProjectionExactExportIntake(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "x.go")
	const data = "package x\n"
	writeFile(t, src, data)
	want := map[string]string{"x.go": fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	files, digest, err := rebuildCensusExport(root, want)
	require.NoError(t, err)
	require.Equal(t, want, files)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("4:x.go:10:"+data))), digest)

	extra := filepath.Join(root, "extra")
	require.NoError(t, os.Mkdir(extra, 0o700))
	_, _, err = rebuildCensusExport(root, want)
	require.ErrorContains(t, err, "undeclared or non-regular export entry")
	require.NoError(t, os.Remove(extra))

	writeFile(t, src, "different bytes")
	_, _, err = rebuildCensusExport(root, want)
	require.ErrorContains(t, err, "export SHA-256")
	require.NoError(t, os.Remove(src))

	target := filepath.Join(t.TempDir(), "x.go")
	writeFile(t, target, data)
	require.NoError(t, os.Symlink(target, src))
	_, _, err = rebuildCensusExport(root, want)
	require.ErrorContains(t, err, "undeclared or non-regular export entry")
}

func TestRebuildNativeCorpusCensus(t *testing.T) {
	for _, pin := range rebuildCensusPins {
		t.Run(pin.name, func(t *testing.T) {
			const prefix = "GORTEX_REBUILD_CENSUS_"
			root := rebuildCensusPath(t, prefix+pin.env+"_ROOT", true)
			manifestPath := rebuildCensusPath(t, prefix+pin.env+"_MANIFEST", false)
			out := rebuildCensusPath(t, prefix+"OUT", true)
			relOut, err := filepath.Rel(root, out)
			require.NoError(t, err)
			require.False(t, relOut == "." || filepath.IsLocal(relOut), "receipt directory must be outside the export")

			b, err := os.ReadFile(manifestPath)
			require.NoError(t, err)
			manifestSHA := fmt.Sprintf("%x", sha256.Sum256(b))
			require.Equal(t, pin.manifestSHA, manifestSHA, "raw P0 manifest bytes")
			var manifest rebuildCensusManifest
			require.NoError(t, json.Unmarshal(b, &manifest))
			require.Equal(t, pin.commit, manifest.Commit)
			require.Positive(t, manifest.FileCount)
			require.Len(t, manifest.Files, manifest.FileCount)
			observed, inputRoot, err := rebuildCensusExport(root, manifest.Files)
			require.NoError(t, err)
			require.Equal(t, pin.inputRoot, inputRoot, "P1-style actual source-byte root")

			cfg := config.Default()
			var configSHA string
			if pin.recipe == "D26-native-YAML" {
				configSHA = observed[".gortex.yaml"]
				require.NotEmpty(t, configSHA, "the native YAML must be in the verified export")
				cfg, err = config.Load(filepath.Join(root, ".gortex.yaml"))
				require.NoError(t, err)
			}
			cfg.Semantic.Enabled = false
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			g := graph.New()
			idx := New(g, reg, cfg.Index, zap.NewNop())
			defer idx.Close()
			idx.SetRootPath(root)
			idx.SetSemanticManager(nil)
			idx.SetResolverLSPHelper(nil)
			require.Nil(t, idx.SemanticManager())
			require.Nil(t, idx.resolver.LSPHelper())
			require.False(t, idx.crashIsolationEnabled(), "census requires native in-process dispatch, not test-binary subprocess fallback")
			require.False(t, idx.deferResolve.Load(), "census is the inline native cold arm")
			pathByKey := make(map[string]string, len(observed))
			for rel := range observed {
				key := idx.relKey(filepath.Join(root, filepath.FromSlash(rel)))
				require.NotContains(t, pathByKey, key, "duplicate native key in exact export")
				pathByKey[key] = rel
			}

			c := newRebuildRecorderCensus(root, observed, 512<<10, 128<<20)
			idx.rebuildEvidenceRecorder = c.observe
			var mu sync.Mutex
			hasResult := make(map[string]bool)
			dispatched := make(map[string][]rebuildCensusFile)
			var rows, skips []rebuildCensusFile
			var nativeErrors []IndexError
			var workers int
			var shadow, flush bool
			idx.rebuildEvidenceCensus = &rebuildEvidenceColdCensus{
				observe: func(wf walkedFile, key, lang, mode string, r *parser.ExtractionResult, skipped bool, err error) {
					row := rebuildCensusFile{GraphKey: key, WalkLanguage: wf.lang, Language: lang, Dispatch: mode, Outcome: "full"}
					switch {
					case err != nil:
						row.Outcome, row.Detail = "error", err.Error()
					case mode == "no_extractor":
						row.Outcome = "no_extractor"
					case r == nil:
						row.Outcome = "no_result"
					case skipped:
						row.Outcome = "skip_stub"
					case extractionDispositionFor(r).omitSecondarySourceScans():
						row.Outcome = "generated_parser_projection"
					}
					if skipped && r != nil && len(r.Nodes) != 0 && r.Nodes[0] != nil {
						for k := range r.Nodes[0].Meta {
							if strings.HasPrefix(k, "skipped_due_to_") {
								row.SkipMarkers = append(row.SkipMarkers, k)
							}
						}
						slices.Sort(row.SkipMarkers)
					}
					mu.Lock()
					hasResult[wf.path] = r != nil
					dispatched[wf.path] = append(dispatched[wf.path], row)
					mu.Unlock()
				},
				finish: func(files []walkedFile, size, content []skippedFile, errs []IndexError, n int, usedShadow, streamingFlush bool) error {
					workers, shadow, flush, nativeErrors = n, usedShadow, streamingFlush, errs
					if len(files) == 0 || len(files) != len(dispatched) {
						return fmt.Errorf("walk admitted %d files, observed %d dispatch paths", len(files), len(dispatched))
					}
					keys := make(map[string]bool, len(files)+len(size)+len(content))
					for _, f := range files {
						got := dispatched[f.path]
						if len(got) != 1 {
							return fmt.Errorf("native dispatch %q: got %d outcomes, want one", f.path, len(got))
						}
						row := got[0]
						row.Path = pathByKey[row.GraphKey]
						if row.Path == "" || keys[row.GraphKey] || row.WalkLanguage == "" {
							return fmt.Errorf("unbound or duplicate admitted path/key %q / %q", row.Path, row.GraphKey)
						}
						keys[row.GraphKey] = true
						rows = append(rows, row)
					}
					for _, group := range []struct {
						outcome string
						files   []skippedFile
					}{{"size", size}, {"content", content}} {
						for _, f := range group.files {
							rel := pathByKey[f.relPath]
							if rel == "" || keys[f.relPath] {
								return fmt.Errorf("unbound or duplicate native walk skip key %q", f.relPath)
							}
							keys[f.relPath] = true
							skips = append(skips, rebuildCensusFile{Path: rel, GraphKey: f.relPath, WalkLanguage: f.lang, Dispatch: "not_admitted", Outcome: group.outcome, Detail: f.reason})
						}
					}
					return nil
				},
			}
			var closure rebuildClosureEvidence
			idx.rebuildEvidencePrelink = func(*contracts.Registry) error {
				if c.err != nil {
					return c.err
				}
				if idx.graph != g || shadow || flush || len(nativeErrors) != 0 {
					return fmt.Errorf("native recorder requires an error-free direct Graph census")
				}
				owners := make(map[string]string, len(rows))
				expected := 0
				for _, row := range rows {
					abs := filepath.Join(root, filepath.FromSlash(row.Path))
					if !hasResult[abs] {
						continue
					}
					expected++
					got := c.inputs[row.Path]
					if got.RawPath != abs || got.GraphPath != idx.prefixPath(row.GraphKey) || got.Language != row.Language || got.Dispatch != row.Dispatch {
						return fmt.Errorf("native recorder batch did not match dispatch for %q: %+v", row.Path, got)
					}
					if row.Outcome == "full" {
						owners[row.Path] = row.Language
					}
				}
				if len(c.inputs) != expected {
					return fmt.Errorf("native recorder got %d batches, want %d", len(c.inputs), expected)
				}
				idx.resolver.RebuildProjectionEvidenceClosure = closure.probe(g, c, owners)
				return nil
			}
			stop := errors.New("native closure observation cut")
			idx.rebuildEvidenceResolved = func(stats *resolver.ResolveStats) error {
				if stats == nil || stats.Incomplete || closure.callers == 0 {
					return fmt.Errorf("native resolver did not complete the closure observation")
				}
				return stop
			}
			result, err := idx.IndexCtx(t.Context(), root)
			require.ErrorIs(t, err, stop)
			require.Nil(t, result, "observation cut must not complete an index")

			effective := make(map[string]int)
			dispatch := make(map[string]int)
			outcomes := make(map[string]int)
			for _, row := range rows {
				if row.Language != "" {
					effective[row.Language]++
				}
				dispatch[row.Dispatch]++
				outcomes[row.Outcome]++
			}
			b, err = json.MarshalIndent(map[string]any{
				"status": "native-closure-observation-not-parity", "native_commit": rebuildProjectionNativeCommit,
				"corpus": pin.name, "recipe": pin.recipe, "input_commit": manifest.Commit, "manifest_sha256": manifestSHA,
				"p0_declared_archive_sha256": manifest.ArchiveSHA256, "source_byte_root": inputRoot, "file_sha256": observed,
				"config_sha256": configSHA, "index_config": cfg.Index, "num_cpu": runtime.NumCPU(), "gomaxprocs": runtime.GOMAXPROCS(0),
				"semantic_manager": "nil", "resolver_lsp_helper": "nil", "store": "native-graph", "workers": workers,
				"shadow": shadow, "streaming_flush": flush, "admitted_count": len(rows), "admitted_files": rows,
				"effective_language_counts": effective, "dispatch_counts": dispatch, "outcome_counts": outcomes,
				"walk_skip_count": len(skips), "walk_skips": skips, "native_errors": nativeErrors,
				"recorder_inputs": len(c.inputs), "recorder_nodes": len(c.nodes), "recorder_sites": len(c.imports),
				"shadowed_node_keys": c.shadowNodes, "shadowed_import_keys": c.shadowSites,
				"hops": closure.hops, "unknown_hops": closure.unknownHops,
				"callers": closure.callers, "unknown_callers": closure.unknownCallers,
				"supported_callers": closure.supportedCallers, "changed_supported_closures": closure.changed,
			}, "", "  ")
			require.NoError(t, err)
			receipt := filepath.Join(out, pin.name+"-native-closure-observation.json")
			f, err := os.OpenFile(receipt, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			require.NoError(t, err)
			_, writeErr := f.Write(b)
			closeErr := f.Close()
			require.NoError(t, writeErr)
			require.NoError(t, closeErr)
			t.Logf("native closure observation saved: %s sha256=%x admitted=%d hops=%d supported_callers=%d changed_closures=%d", receipt, sha256.Sum256(b), len(rows), len(closure.hops), closure.supportedCallers, len(closure.changed))
			require.Zero(t, closure.unknownHops+len(closure.unknownCallers), "unproved native closure attribution; see observation receipt")
		})
	}
}
