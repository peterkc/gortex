package indexer

import (
	"encoding/hex"
	"maps"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/merkle"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

func TestRebuildCloneReceiptMatchesNativeSurvivor(t *testing.T) {
	const path = "example.rs"
	const id = path + "::same"
	const firstBody = "fn same(a: i32, b: i32) -> i32 { let sum = a + b; let product = a * b; sum + product }\n"
	const secondBody = "fn same(a: i32) -> i32 { let mut sum = 0; for i in 0..a { sum += i * i; } sum - a + a * a }\n"
	src := []byte(firstBody + secondBody + "struct same;\n")
	first := &graph.Node{ID: id, Kind: graph.KindFunction, Name: "same", FilePath: path, Language: "rust", StartLine: 1, EndLine: 1}
	otherBody := *first
	otherBody.StartLine, otherBody.EndLine = 2, 2
	second := &otherBody
	class := &graph.Node{ID: id, Kind: graph.KindType, Name: "same", FilePath: path, Language: "rust", StartLine: 3, EndLine: 3}
	applyCloneSignatures(src, &parser.ExtractionResult{Nodes: []*graph.Node{first, second}})
	for _, n := range []*graph.Node{first, second} {
		require.NotEmpty(t, n.Meta[cloneShinglesMetaKey])
	}
	require.NotEqual(t, first.Meta[cloneShinglesMetaKey], second.Meta[cloneShinglesMetaKey])
	require.NotEqual(t, first.Meta[cloneTokensMetaKey], second.Meta[cloneTokensMetaKey])
	for _, tc := range []struct {
		name   string
		nodes  []*graph.Node
		winner *graph.Node
	}{
		{"function_then_type", []*graph.Node{first, class}, class},
		{"type_then_function", []*graph.Node{class, first}, first},
		{"two_shingled_functions", []*graph.Node{first, second}, second},
		{"function_type_function", []*graph.Node{first, class, second}, second},
		{"type_function_type", []*graph.Node{class, first, class}, class},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Native's shadow route drains only surviving nodes to SQLite.
			// A cold build that skips the shadow (size limit or disabled) and
			// later per-file reindexes write directly to SQLite. Both keep the
			// replaced callable's shingle row, which can stamp clone_sig on
			// the surviving node.
			g := graph.New()
			g.AddBatch(tc.nodes, nil)
			want := g.GetNode(id)
			require.Same(t, tc.winner, want, "the Native shadow keeps the last full node")
			shingles, _ := want.Meta[cloneShinglesMetaKey].([]uint64)
			tokens, hasTokens := want.Meta[cloneTokensMetaKey]
			if shingles == nil {
				require.False(t, hasTokens)
			} else {
				require.Positive(t, tokens)
			}

			// The receipt producer owns its extraction output, not the Native graph.
			var nodes []*graph.Node
			for _, n := range tc.nodes {
				copy := *n
				copy.Meta = maps.Clone(n.Meta)
				nodes = append(nodes, &copy)
			}
			idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			ext := metadataFixtureExtractor{result: &parser.ExtractionResult{Nodes: nodes}}
			facts, err := idx.extractPreparedRebuildFileInto(t.Context(), path, ext, src, src, nil)
			require.NoError(t, err)
			payload := encodeRebuildTestParseFacts(t, facts)
			facts, err = store_pebble.DecodeContractParseFactsBase(payload)
			require.NoError(t, err)
			build, _ := openRebuildTestFileStore(t)
			require.NoError(t, build.AddParsedFile("", facts))
			view := build.RebuildView()
			require.NoError(t, view.CheckRebuildCloneInput(t.Context(), want, shingles))
			got, err := view.Node(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, want.Kind, got.Kind)
			require.Equal(t, want.StartLine, got.StartLine)
			gotShingles, _ := got.Meta[cloneShinglesMetaKey].([]uint64)
			require.Equal(t, shingles, gotShingles)
			require.Equal(t, tokens, got.Meta[cloneTokensMetaKey])

			var cohort []rebuildCloneInput
			require.NoError(t, visitRebuildCloneInputs(t.Context(), view, func(yield func(store_pebble.ParseFacts, error) bool) {
				yield(facts, nil)
			}, func(row rebuildCloneInput) error {
				cohort = append(cohort, row)
				return nil
			}))
			if shingles == nil {
				require.Empty(t, cohort)
			} else {
				require.Equal(t, []rebuildCloneInput{{ID: id, FilePath: path, Language: "rust",
					Line: want.StartLine, Tokens: tokens.(int), Shingles: shingles}}, cohort)
			}
		})
	}
}

const rebuildCloneFunction = `function Collision(a, b) {
  const sum = a + b;
  const product = a * b;
  const difference = a - b;
  return sum + product + difference;
}
`

func TestRebuildCloneCollisionCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the staged checkout worker is not supported on Windows")
	}
	for _, tc := range []struct {
		name     string
		ext      parser.Extractor
		typeDecl string
	}{
		{"collision.js", languages.NewJavaScriptExtractor(), "{\n  class Collision {}\n}\n"},
		{"collision.ts", languages.NewTypeScriptExtractor(), "type Collision = string;\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, src := rebuildInputFixture(t)
			parseDir := t.TempDir()
			body := rebuildCloneFunction + tc.typeDecl
			raw, err := tc.ext.Extract(tc.name, []byte(body))
			require.NoError(t, err)
			defer raw.ReleaseTree()
			id := tc.name + "::Collision"
			applyCloneSignatures([]byte(body), raw)
			var claims []*graph.Node
			for _, n := range raw.Nodes {
				if n.ID == id {
					claims = append(claims, n)
				}
			}
			require.Len(t, claims, 2)
			require.Equal(t, graph.KindFunction, claims[0].Kind)
			require.NotEmpty(t, claims[0].Meta[cloneShinglesMetaKey])
			require.Equal(t, graph.KindType, claims[1].Kind)
			require.NotContains(t, claims[1].Meta, cloneShinglesMetaKey)

			reg := parser.NewRegistry()
			reg.Register(tc.ext)
			// The per-file reparse agrees with Native's shadow route here only
			// because the store is in memory and has no ready clone index.
			native := graph.New()
			idx := New(native, reg, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			idx.SetRootPath(root)
			check := func(t *testing.T, body string, survivor graph.NodeKind) {
				t.Helper()
				writeRebuildTSAliasFixtureFile(t, root, tc.name, body)
				require.NoError(t, idx.indexFile(filepath.Join(root, tc.name), false))
				want := native.GetNode(id)
				require.NotNil(t, want)
				require.Equal(t, survivor, want.Kind)
				shingles, _ := want.Meta[cloneShinglesMetaKey].([]uint64)
				if survivor == graph.KindFunction {
					require.NotEmpty(t, shingles, "fixture's callable must be shingled")
				}
				full := rebuildJSTSCheckoutCutsAt(t, src, parseDir, false, nil)
				// Full Search finalizes the raw clone metadata into a sidecar.
				rows, err := full.LoadCloneShingles("")
				require.NoError(t, err)
				if shingles == nil {
					require.Empty(t, rows)
				} else {
					require.Equal(t, map[string][]uint64{id: shingles}, rows)
				}
				var wantNodes, gotNodes []graph.Node
				for _, n := range native.GetFileNodes(tc.name) {
					copy := *n
					copy.Meta = nil
					wantNodes = append(wantNodes, copy)
				}
				for _, n := range full.GetFileNodes(tc.name) {
					copy := *n
					copy.Meta = nil
					gotNodes = append(gotNodes, copy)
				}
				require.ElementsMatch(t, wantNodes, gotNodes)
				require.NoError(t, full.ReadError())
			}
			check(t, body, graph.KindType)
			if tc.name == "collision.js" {
				t.Run("remove_type", func(t *testing.T) {
					check(t, rebuildCloneFunction, graph.KindFunction)
				})
			}
		})
	}
}

func TestRebuildCloneReceiptDistinctIDsUnchanged(t *testing.T) {
	const path = "example.js"
	body := []byte(rebuildCloneFunction + "class Other {}\n")
	ext := languages.NewJavaScriptExtractor()
	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	facts, _, err := idx.extractPreparedRebuildFileWithContractFacts(t.Context(), path, ext, body, body)
	require.NoError(t, err)
	var ids []string
	for _, n := range facts.Nodes {
		ids = append(ids, n.ID)
	}
	require.Equal(t, []string{path, path + "::Collision", path + "::Other"}, ids)
	shingles, _, ok := clones.Shingles(rebuildCloneFunction)
	require.True(t, ok)
	require.Equal(t, map[string][]uint64{path + "::Collision": shingles}, facts.Shingles)
}

// Signed-only inputs are modeled as checked receipts because clone signatures
// are finalized after extraction.
func TestRebuildHeldCloneCountFollowsSurvivor(t *testing.T) {
	const path, lang = "held.rs", "rust"
	id := path + "::Same"
	sig, ok := clones.SignatureFromShingles([]uint64{1, 2, 3, 4, 5, 6, 7, 8}, 0)
	require.True(t, ok)
	callable := &graph.Node{ID: id, Name: "Same", Kind: graph.KindFunction, FilePath: path,
		Language: lang, StartLine: 1, EndLine: 1, Meta: map[string]any{cloneSigMetaKey: clones.EncodeSignature(sig)}}
	typ := &graph.Node{ID: id, Name: "Same", Kind: graph.KindType, FilePath: path,
		Language: lang, StartLine: 2, EndLine: 2}
	for _, tc := range []struct {
		name  string
		nodes []*graph.Node
		want  map[string]uint64
	}{
		{"signed_then_type", []*graph.Node{callable, typ}, map[string]uint64{}},
		{"type_then_signed", []*graph.Node{typ, callable}, map[string]uint64{lang: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := parser.NewRegistry()
			reg.Register(languages.NewRustExtractor())
			idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
			idx.installRebuildParsePolicy(rebuildParsePolicy{})
			t.Cleanup(idx.Close)
			input := rebuildInput{Path: path, Language: lang, Kind: merkle.RegularFile, Size: 1, Content: rebuildDigest{1}}
			recipe := rebuildDigest{2}
			store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
			facts := store_pebble.ParseFacts{
				EffectiveLanguage: lang, Nodes: tc.nodes,
				File: graph.FileMetaRow{FilePath: path, Size: 1, ContentHash: "test", NodeCount: len(tc.nodes)},
			}
			require.NoError(t, store.write(input.parseKey(idx.rebuildExtractorRecipe(recipe, input)), encodeRebuildTestParseFacts(t, facts)))

			build, workDir := openRebuildTestFileStore(t)
			inputs := []rebuildInput{input}
			root, err := rebuildInputRoot(inputs)
			require.NoError(t, err)
			digest, err := hex.DecodeString(root)
			require.NoError(t, err)
			job := rebuildFileStages{
				workDir: workDir, incarnation: rebuildTestIncarnation, inputs: inputs,
				recipes: map[string]rebuildDigest{lang: recipe}, retainFileGraph: true,
				witness: store_pebble.Witness{
					Input: store_pebble.HeadDigest(digest), Recipe: store_pebble.HeadDigest{3},
					Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest,
				},
			}
			counts, err := idx.buildRebuildFileStages(t.Context(), nil, store, build, job, func(store_pebble.StageTables) error { return nil })
			require.NoError(t, err)
			require.EqualValues(t, 1, counts.reused)
			require.Equal(t, tc.want, counts.census.heldCloneByLanguage)
		})
	}
}
