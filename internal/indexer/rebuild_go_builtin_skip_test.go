package indexer

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

// Stock Go has no asset class. Exercise checked content skips with the real
// Go extractor registered as a document asset for this fixture only.
type rebuildDocumentGoExtractor struct{ *languages.GoExtractor }

func (rebuildDocumentGoExtractor) AssetClass() parser.AssetClass { return parser.AssetDocument }

func TestRebuildGoBuiltinScopeWithSkippedSibling(t *testing.T) {
	const caller = "p/use.go"
	const control = "p/other/use.go"
	const sibling = "p/large.go"
	const callerSource = "package p\nfunc use(xs []int) int {\n\treturn len(xs)\n}\n"
	for _, tc := range []struct {
		name, reason string
		maxFileSize  int64
		retain       bool
	}{
		{"size", "size", 128, true},
		{"content", skipReasonLargeDocument, 1024, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, src := rebuildInputFixture(t)
			build, workDir := openRebuildTestFileStore(t)
			cfg := config.Default().Index
			cfg.MaxFileSize = tc.maxFileSize
			cfg.Content.MaxDocumentBytes = 64
			cfg.Content.MaxImageBytes = 64
			reg := parser.NewRegistry()
			goExtractor := languages.NewGoExtractor()
			if tc.name == "content" {
				reg.Register(rebuildDocumentGoExtractor{goExtractor})
			} else {
				reg.Register(goExtractor)
			}
			reg.Register(languages.NewImageAssetExtractor())
			idx := New(graph.New(), reg, cfg, zap.NewNop())
			t.Cleanup(idx.Close)
			idx.installRebuildParsePolicy(freezeRebuildParsePolicy(root, cfg))
			idx.SetRootPath(root)

			job := rebuildFileStages{
				workDir: workDir, incarnation: rebuildTestIncarnation,
				recipes: map[string]rebuildDigest{"go": {1}}, retainFileGraph: tc.retain,
				classifications: make(map[string]rebuildClassificationFact),
				witness: store_pebble.Witness{
					Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile,
					Stage: store_pebble.StageManifest, PlatformCatalogRevision: graph.PlatformCatalogRevision,
				},
			}
			gate := idx.newContentAdmissionGate()
			for _, f := range []struct{ path, body string }{
				{caller, callerSource},
				{control, callerSource},
				{sibling, "package p\nfunc len(xs []int) int { return 1 }\n// " + strings.Repeat("x", 160) + "\n"},
				{"p/other/large.gif", strings.Repeat("x", 96)},
			} {
				path := filepath.Join(root, f.path)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				writeFile(t, path, f.body)
				var prefixBudget int64 // all four names have registered suffixes
				input, _, err := idx.freezeRebuildRegularLeaf(ctx, src.FrozenRoot(), f.path, 0, rebuildGitTracked, gate, 1024, &prefixBudget,
					func(row rebuildSidecarRow) error {
						require.NoError(t, row.check())
						job.classifications[string(row.Path)] = *row.Classification
						return nil
					})
				require.NoError(t, err)
				if input != nil {
					job.inputs = append(job.inputs, *input)
				}
			}
			require.Len(t, job.inputs, 2)
			require.Len(t, job.classifications, 2)
			rootHex, err := rebuildInputRoot(job.inputs)
			require.NoError(t, err)
			digest, err := hex.DecodeString(rootHex)
			require.NoError(t, err)
			job.witness.Input = store_pebble.HeadDigest(digest)
			store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
			counts, err := idx.buildRebuildFileStages(ctx, src, store, build, job, func(store_pebble.StageTables) error { return nil })
			require.NoError(t, err)
			view := build.RebuildView()
			skip, err := view.Node(ctx, sibling)
			require.NoError(t, err)
			require.NotNil(t, skip)
			require.Equal(t, tc.reason, skip.Meta["skip_reason"])
			require.NoError(t, resolver.RunRebuildMain(ctx, build, store_pebble.RebuildLinkOptions{ScratchParent: workDir, SpillBytes: 1 << 20}, resolver.RebuildMainInputs{
				SelectCallers: counts.census.selectPendingCallers,
				Receipts:      counts.census.receipts,
			}))
			require.NoError(t, build.SettleRebuildPlatformCalls(ctx, func(path string) string {
				return counts.census.byPath[counts.census.originByGraphPath[path]]
			}))

			status := make(map[string]graph.LinkStatus)
			require.NoError(t, view.VisitEdges(ctx, func(e *graph.Edge) error {
				if e.Kind != graph.EdgeCalls {
					return nil
				}
				require.Equal(t, e.FilePath+"::use", e.From)
				require.Equal(t, "builtin::go::len", e.To)
				require.Equal(t, 3, e.Line)
				require.NotContains(t, status, e.FilePath)
				got, ok := e.LinkStatus()
				require.True(t, ok)
				status[e.FilePath] = got
				return nil
			}))
			require.Len(t, status, 2)
			require.Equal(t, graph.LinkStatusProbablePlatform, status[caller], "skipped Go sibling could shadow len")
			require.Equal(t, graph.LinkStatusPlatform, status[control], "other directory has only a non-Go skip")
		})
	}
}
