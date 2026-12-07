package indexer

import (
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildContractHeldTypeCoverage(t *testing.T) {
	ctx := t.Context()
	// Pin native scan order: one shard preserves insertion order for a name.
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	g := graph.New()
	idx := newTestIndexer(g)
	idx.SetRootPath(t.TempDir())
	idx.registry.Register(languages.NewPythonExtractor())
	idx.registry.Register(languages.NewJavaExtractor())
	t.Cleanup(idx.Close)
	b, err := store_pebble.OpenBuild(t.TempDir(), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	head, err := store_pebble.OpenHead(t.TempDir(), rebuildTestIncarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
	job := rebuildFileStages{recipes: map[string]rebuildDigest{"go": {1}, "python": {2}, "java": {3}}}
	census := &rebuildExtractorCensus{byPath: map[string]string{}, originByGraphPath: map[string]string{}}
	var manifestFiles []store_pebble.ManifestFile
	native := contracts.NewRegistry()
	add := func(file, lang, text string, rows ...contracts.Contract) {
		t.Helper()
		src := []byte(text)
		require.NoError(t, os.WriteFile(filepath.Join(idx.rootPath, file), src, 0o600))
		ext, ok := idx.registry.GetByLanguage(lang)
		require.True(t, ok)
		base, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, file, ext, src, src)
		require.NoError(t, err)
		require.Empty(t, facts.Records)
		require.Empty(t, facts.Questions)
		facts.Records = rows
		for _, n := range base.Nodes {
			if n.Kind == graph.KindFunction && n.Name == "ReadHeld" {
				// Go-form vote in a held receipt. F does not hold Go files.
				n.Meta["signature"] = "func ReadHeld() LostPayload"
			}
		}
		g.AddBatch(base.Nodes, base.Edges)
		native.AddAllScoped(cloneContractRecords(rows), "", "", "")
		input := rebuildInput{Path: file, Language: lang, Size: int64(len(src))}
		wire, err := store_pebble.EncodeContractParseFacts(base, facts)
		require.NoError(t, err)
		require.NoError(t, store.write(input.parseKey(idx.rebuildExtractorRecipe(job.recipes[lang], input)), wire))
		job.inputs = append(job.inputs, input)
		census.admitted++
		census.byPath[file], census.originByGraphPath[file] = base.EffectiveLanguage, file
		manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: file, Language: lang, Kind: 'f', Size: input.Size})
		if lang == "go" {
			require.NoError(t, b.AddParsedFile("", base))
		} else {
			require.NoError(t, b.AddRebuildDeferredFile("", base, func(string) (bool, error) { return true, nil }))
		}
	}
	const heldFile, heldModels, liveModels, selected = "held.py", "a_models.py", "live.go", "selected.go"
	provider := func(file, route, field, value string) contracts.Contract {
		return contracts.Contract{ID: "http::GET::/" + route, FilePath: file, Type: contracts.ContractHTTP, Role: contracts.RoleProvider,
			Line: 1, Meta: map[string]any{field: value}}
	}
	bareMissing := provider("bare_missing.go", "bare-missing", "response_type", "HeldType")
	bareShared := provider("api.go", "bare-shared", "response_type", "BareShared")
	bareAmbiguous := provider("ambiguous.go", "bare-ambiguous", "response_type", "Ambiguous")
	bareWrongKind := provider("wrong_kind.go", "bare-wrong-kind", "response_type", "OnlyFunction")
	const promotedModels = "models.go"
	call := func(file, route, name string) contracts.Contract {
		c := provider(file, route, "response_expr", "result")
		c.SymbolID = file + "::" + name
		return c
	}
	callMissing := call("call_missing.go", "call-missing", "ServeMissing")
	callShared := call("call_shared.go", "call-shared", "ServeShared")
	callHeld := call("call_held.go", "call-held", "ServeHeld")
	callSignatureless := call("no_signature.go", "call-no-signature", "ServeSignatureless")
	const lostModel, heldLostModel, heldBareModel, heldCallModel = "lost_model.go", "a_lost_model.py", "a_bare_model.py", "a_call_model.py"
	callWrongKind := call("call_wrong_kind.go", "call-wrong-kind", "ServeWrongKind")
	callWrongReceiver := call("call_wrong_receiver.go", "call-wrong-receiver", "ServeWrongReceiver")
	callAmbiguous := call("call_ambiguous.go", "call-ambiguous", "ServeAmbiguous")
	const callModels = "call_models.go"
	sibling := provider("b.go", "call-shared", "response_type", "prior")
	sibling.SymbolID = callShared.SymbolID
	missSibling := provider("held_sibling.go", "call-held", "response_type", "prior")
	missSibling.SymbolID = callHeld.SymbolID
	kept := provider(selected, "kept", "response_type", selected+"::SharedModel")
	coveredBare := provider("api_covered.go", "covered-bare", "response_type", "SharedModel")
	add(bareMissing.FilePath, "go", "package p\n", bareMissing)
	add(bareShared.FilePath, "go", "package p\n", bareShared)
	add(coveredBare.FilePath, "go", "package p\n", coveredBare)
	add(bareAmbiguous.FilePath, "go", "package p\ntype Ambiguous struct{}\n", bareAmbiguous)
	add(bareWrongKind.FilePath, "go", "package p\n", bareWrongKind)
	add(promotedModels, "go", "package p\ntype BareShared struct{ ID string }\n")
	add(sibling.FilePath, "go", "package p\n", sibling)
	add(missSibling.FilePath, "go", "package p\n", missSibling)
	add(callModels, "go", "package p\ntype CallShared struct{ ID string }\n")
	add(heldLostModel, "python", "class LostPayload: pass\n")
	add(lostModel, "go", "package p\ntype LostPayload struct{ ID string }\n")
	add(heldBareModel, "python", "class HeldType: pass\n")
	add(heldCallModel, "python", "class CallMissing: pass\n")
	add("Reader.java", "java", "interface Reader { int ReadSignatureless(); }\n")
	add(callSignatureless.FilePath, "go", `package p
func ServeSignatureless() { result := ReadSignatureless(); _ = result }
`, callSignatureless)
	add(callHeld.FilePath, "go", `package p
func ServeHeld() { result := ReadHeld(); _ = result }
`, callHeld)
	add(callMissing.FilePath, "go", `package p
func ReadMissing() CallMissing { panic("") }
func ServeMissing() { result := ReadMissing(); _ = result }
`, callMissing)
	add(callShared.FilePath, "go", `package p
func ReadShared() CallShared { return CallShared{} }
func ServeShared() { result := ReadShared(); _ = result }
`, callShared)
	add(callWrongKind.FilePath, "go", `package p
func ReadKind() int { return 1 }
func ServeWrongKind() { result := ReadKind(); _ = result }
`, callWrongKind)
	add(callWrongReceiver.FilePath, "go", `package p
type Items struct{}
func (i Items) Fetch() int { return 1 }
func ServeWrongReceiver(items Items) { result := items.Fetch(); _ = result }
`, callWrongReceiver)
	add(callAmbiguous.FilePath, "go", `package p
func ReadConflict() int { return 1 }
func ServeAmbiguous() { result := ReadConflict(); _ = result }
`, callAmbiguous)
	add("conflict.go", "go", `package p
func ReadConflict() string { return "" }
`)
	add(heldFile, "python", "pass\n",
		provider(heldFile, "held-full", "response_type", liveModels+"::FullModel"),
		provider(heldFile, "held-bare", "response_type", "BareModel"),
		provider(heldFile, "held-py", "response_type", "PyOnly"),
		provider(heldFile, "held-ambiguous", "response_type", "BareShared"),
		provider(heldFile, "held-covered", "response_type", kept.Meta["response_type"].(string)),
	)
	add(liveModels, "go", "package p\ntype FullModel struct{ ID string }\ntype BareModel struct{ ID string }\n")
	add(heldModels, "python", `class BareShared: pass
class CallShared: pass
class PyOnly: pass
class SharedModel: pass
class Ambiguous: pass
class ReadKind: pass
class Other:
    def Fetch(self): pass
def ReadHeld(): pass
def ReadConflict(): pass
def OnlyFunction(): pass
`)
	add(selected, "go", "package p\ntype SharedModel struct{ ID string }\ntype Ambiguous struct{}\n", kept)

	slices.SortFunc(job.inputs, func(a, b rebuildInput) int { return strings.Compare(a.Path, b.Path) })
	idx.upgradeContractBareTypeRefs(native)
	require.Equal(t, heldBareModel+"::HeldType", native.ByID(bareMissing.ID)[0].Meta["response_type"])
	require.Equal(t, "BareShared", native.ByID(bareShared.ID)[0].Meta["response_type"])
	require.Equal(t, "SharedModel", native.ByID(coveredBare.ID)[0].Meta["response_type"])
	require.Equal(t, liveModels+"::BareModel", native.ByID("http::GET::/held-bare")[0].Meta["response_type"])
	require.Equal(t, heldModels+"::PyOnly", native.ByID("http::GET::/held-py")[0].Meta["response_type"])
	idx.resolveCallReturnTypes(native)
	// The native response type pick from two matches: accepted known-wrong for
	// now; a later link-accuracy change must fix or withhold it.
	require.Len(t, native.ByID(callHeld.ID), 2)
	for _, c := range native.ByID(callHeld.ID) {
		require.Equal(t, heldLostModel+"::LostPayload", c.Meta["response_type"])
	}
	javaMethod := g.GetNode("Reader.java::ReadSignatureless")
	require.NotNil(t, javaMethod)
	require.Equal(t, graph.KindMethod, javaMethod.Kind)
	require.NotContains(t, javaMethod.Meta, "signature")
	require.Equal(t, heldCallModel+"::CallMissing", native.ByID(callMissing.ID)[0].Meta["response_type"])
	for _, input := range job.inputs {
		require.NoError(t, os.Remove(filepath.Join(idx.rootPath, input.Path)))
	}

	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifestFiles, store_pebble.Witness{
		Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Stage: store_pebble.StageManifest,
		Profile: store_pebble.FullProfile, PlatformCatalogRevision: graph.PlatformCatalogRevision,
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	files, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, rebuildTestIncarnation)
	require.NoError(t, err)
	fileBase, err := b.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, files)
	require.NoError(t, err)
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	view := b.RebuildView()
	r := rebuildContractReceiptReader{idx: idx, job: job, store: store, census: census, linkView: view,
		markIsolationAffected: func(file string, kind contracts.ContractType, language string) error {
			return b.MarkRebuildContractIsolationAffected(ctx, "", file, kind, language)
		},
		visitIsolationAffected: func(yield func(store_pebble.RebuildContractBatch) error) error {
			_, err := b.VisitRebuildContractIsolationAffected(ctx, yield)
			return err
		},
	}
	f, err := idx.readRebuildEarlyContractFacts(ctx, view, job, store, census, nil, nil, &rebuildEarlyBudget{ctx: ctx, limit: rebuildEarlyInventoryBytes})
	require.NoError(t, err)
	early, err := f.finish(ctx, view, "", "", "")
	require.NoError(t, err)
	var tables store_pebble.StageTables
	_, err = r.withRebuildContractSources(ctx, b, t.TempDir(), rebuildGoManifest{Path: "go.mod"}, 1, func(read func(func(contracts.Contract) error) error) error {
		return r.withRebuildContractProducer(ctx, b, read, orderedEarlyContractIDs(early), func(preflight iter.Seq2[store_pebble.RebuildContractBatch, error], seal func(string, store_pebble.RelationsBase) (store_pebble.StageTables, error)) error {
			var omitted []string
			var sawMissSibling bool
			for batch, err := range preflight {
				require.NoError(t, err)
				for _, edge := range batch.Edges {
					if edge.Kind == graph.EdgeProvides && edge.FilePath == missSibling.FilePath {
						sawMissSibling = true
						require.Equal(t, contractOwnerEdgeMeta(missSibling), edge.Meta, "a coverage-only visit must not patch the sibling")
					}
				}
				for _, row := range batch.Omitted {
					require.Equal(t, contracts.ContractHTTP, row.Type)
					omitted = append(omitted, row.FilePath+":"+row.ID)
				}
			}
			require.True(t, sawMissSibling)
			require.ElementsMatch(t, []string{
				bareMissing.FilePath + ":", bareShared.FilePath + ":", callHeld.FilePath + ":", callMissing.FilePath + ":", callShared.FilePath + ":",
				heldFile + ":http::GET::/held-full", heldFile + ":http::GET::/held-bare", heldFile + ":http::GET::/held-py",
				heldFile + ":http::GET::/held-ambiguous", heldFile + ":http::GET::/held-covered",
				promotedModels + ":", callModels + ":", sibling.FilePath + ":", missSibling.FilePath + ":", coveredBare.FilePath + ":", lostModel + ":",
				liveModels + ":http::GET::/held-full", liveModels + ":http::GET::/held-bare", heldModels + ":http::GET::/held-py",
				heldBareModel + ":", heldCallModel + ":", heldLostModel + ":", heldModels + ":",
			}, omitted)
			require.NoError(t, b.RestoreRebuildDeclarations(ctx))
			relations, err := b.PrepareRelations(ctx, t.TempDir(), fileBase, r.extractorOf)
			require.NoError(t, err)
			relations.Witness.Relations = &store_pebble.RelationCoverage{DeferredLanguages: []string{"java", "python"}}
			base, err := b.RetainRelations(ctx, fileBase, relations)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, relations)
			require.NoError(t, err)
			tables, err = seal(t.TempDir(), base)
			return err
		})
	})
	require.NoError(t, err)
	require.EqualValues(t, 23, tables.Witness.Contracts.OmittedRecords)
	_, err = head.PublishStage(ctx, tables)
	require.NoError(t, err)
	snap := head.OpenSnapshot()
	defer snap.Close()
	for _, file := range []string{bareMissing.FilePath, bareShared.FilePath, callHeld.FilePath, callMissing.FilePath, callShared.FilePath, liveModels, heldModels, promotedModels, callModels, sibling.FilePath, missSibling.FilePath, coveredBare.FilePath, lostModel, heldLostModel, heldBareModel, heldCallModel} {
		partial, err := snap.ContractCoverageContext(ctx, contracts.ReadScope{FilePaths: []string{file}, Types: []contracts.ContractType{contracts.ContractHTTP}}, true)
		require.ErrorIs(t, err, contracts.ErrContractCoverageIncomplete, file)
		require.True(t, partial, file)
	}
	for _, file := range []string{selected, bareAmbiguous.FilePath, bareWrongKind.FilePath, callWrongReceiver.FilePath, callWrongKind.FilePath, callAmbiguous.FilePath, callSignatureless.FilePath} {
		partial, err := snap.ContractCoverageContext(ctx, contracts.ReadScope{FilePaths: []string{file}, Types: []contracts.ContractType{contracts.ContractHTTP}}, true)
		require.NoError(t, err, file)
		require.False(t, partial, file)
	}
	for _, tc := range []struct {
		c    contracts.Contract
		want string
	}{
		{bareMissing, "HeldType"},
		{bareShared, promotedModels + "::BareShared"},
		{coveredBare, selected + "::SharedModel"},
		{bareAmbiguous, "Ambiguous"},
		{bareWrongKind, "OnlyFunction"},
		{callHeld, ""},
		{callSignatureless, ""},
		{callMissing, "CallMissing"},
		{callShared, callModels + "::CallShared"},
		{callWrongKind, "int"},
		{callWrongReceiver, "int"},
		{callAmbiguous, ""},
	} {
		n := snap.GetNode(tc.c.ID)
		require.NotNil(t, n, tc.c.ID)
		meta, ok := n.Meta["contract_meta"].(map[string]any)
		require.True(t, ok)
		got, _ := meta["response_type"].(string)
		require.Equal(t, tc.want, got, tc.c.ID)
	}
	require.Equal(t, sibling.FilePath, snap.GetNode(callShared.ID).FilePath, "the cross-file sibling wins canonical publication")
	shapes, err := snap.ContractShapesContext(ctx, []string{lostModel + "::LostPayload", heldLostModel + "::LostPayload", heldBareModel + "::HeldType", heldCallModel + "::CallMissing", callModels + "::CallShared", liveModels + "::FullModel", liveModels + "::BareModel", heldModels + "::PyOnly", selected + "::SharedModel", promotedModels + "::BareShared"})
	require.NoError(t, err)
	require.Len(t, shapes, 3)
	require.NotNil(t, shapes[callModels+"::CallShared"])
	require.NotNil(t, shapes[promotedModels+"::BareShared"])
	require.NotNil(t, shapes[selected+"::SharedModel"])
}
