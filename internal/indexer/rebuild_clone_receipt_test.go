package indexer

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddBatch(tc.nodes, nil)
			want := g.GetNode(id)
			require.Same(t, tc.winner, want, "Native keeps the last full node")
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
	facts, suffix, err := idx.extractPreparedRebuildFileWithContractFacts(t.Context(), path, ext, body, body)
	require.NoError(t, err)
	require.Len(t, facts.Nodes, 3)
	require.NotEmpty(t, facts.Shingles[path+"::Collision"])
	payload, err := store_pebble.EncodeContractParseFacts(facts, suffix)
	require.NoError(t, err)
	// Complete encoded receipt at the pre-fix baseline for these distinct IDs.
	require.Equal(t, "c689328e3ccdb3b2ab7f6e6c1d00454fda3347dd517a8ef3002adb5bdb8350d2", fmt.Sprintf("%x", sha256.Sum256(payload)))
}
