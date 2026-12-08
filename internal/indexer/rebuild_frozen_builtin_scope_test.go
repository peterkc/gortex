package indexer

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

func TestRebuildFrozenBuiltinReceiverAncestry(t *testing.T) {
	const (
		source = "import * as fs from 'fs';\nexport function Caller() { return fs.readFile(); }\n"
		stub   = "unresolved::extern::fs::readFile"
		live   = "stdlib::fs::readFile"
	)
	for _, tc := range []struct {
		name, caller, want string
	}{
		{"configFree", "app/deep/use.ts", live},
		{"parentExtends", "app/deep/use.ts", stub},
		{"missingAncestorRow", "app/deep/use.ts", stub},
		{"skippedAncestor", "build/deep/use.ts", stub},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, src := rebuildInputFixture(t)
			writeRebuildTSAliasFixtureFile(t, root, tc.caller, source)
			if tc.name == "parentExtends" {
				writeRebuildTSAliasFixtureFile(t, root, "app/tsconfig.json", `{"extends":"../configs/base.json"}`)
				writeRebuildTSAliasFixtureFile(t, root, "configs/base.json", `{"compilerOptions":{"paths":{"fs":["../lib/fs.ts"]}}}`)
				writeRebuildTSAliasFixtureFile(t, root, "lib/fs.ts", "export function readFile() {}")
			}
			if tc.name == "skippedAncestor" {
				writeRebuildTSAliasFixtureFile(t, root, "build/tsconfig.json", `{"compilerOptions":{"noEmit":true}}`)
			}
			reg := parser.NewRegistry()
			reg.Register(languages.NewTypeScriptExtractor())
			idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			req := rebuildBuildRequest{Root: root, Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{1}}}
			err := withRebuildCheckoutBuildInputs(ctx, t.TempDir(), src, req, nil, false,
				func(key string, mode fs.FileMode, member rebuildGitMember, raw *int64, emit func(rebuildSidecarRow) error) (rebuildCheckoutLeaf, error) {
					return idx.freezeRebuildCheckoutLeaf(ctx, src.FrozenRoot(), key, mode, member, nil, 1024, raw, emit)
				}, func(epoch rebuildCheckoutInputs, raw *int64, emit func(rebuildSidecarRow) error) (string, error) {
					return captureRebuildCheckoutResolverInputs(ctx, src, epoch, true, raw, func(row rebuildSidecarRow) error {
						// Seal an incomplete proof, not a proved absence or a corrupt sidecar.
						if tc.name == "missingAncestorRow" && row.Kind == rebuildTSAliasConfigFact && string(row.Path) == "jsconfig.json" {
							return nil
						}
						return emit(row)
					})
				}, func(lease string, bound rebuildBuildRequest, inputs []rebuildInput) error {
					digest := rebuildDigest(bound.Witness.FrozenInputs)
					_, rows, err := openRebuildResolverConfigFacts(ctx, lease, digest)
					require.NoError(t, err)
					switch tc.name {
					case "parentExtends":
						require.True(t, rows["app/tsconfig.json"].Present)
						require.Nil(t, rows["app/tsconfig.json"].Config)
					case "missingAncestorRow":
						require.NotContains(t, rows, "jsconfig.json")
						// Alias replay refuses this incomplete sidecar before the builtin gate.
						require.False(t, rows.receiverScopeClear(tc.caller))
						return nil
					case "skippedAncestor":
						require.Contains(t, rows, "build/tsconfig.json")
						require.False(t, rows["build/tsconfig.json"].Present)
					}
					census := &rebuildExtractorCensus{
						admitted: uint64(len(inputs)), byPath: make(map[string]string), originByGraphPath: make(map[string]string),
					}
					for _, in := range inputs {
						census.byPath[in.Path] = in.Language
						census.originByGraphPath[in.Path] = in.Path
					}
					require.Equal(t, "typescript", census.byPath[tc.caller])
					build, err := store_pebble.OpenBuild(filepath.Join(lease, "working"), store_pebble.FullProfile)
					require.NoError(t, err)
					defer func() { require.NoError(t, build.Close()) }()
					from := tc.caller + "::Caller"
					build.AddBatch([]*graph.Node{
						{ID: tc.caller, Kind: graph.KindFile, FilePath: tc.caller, Language: "typescript", Meta: map[string]any{graph.RebuildJSTSModuleMeta: []string{"module"}}},
						{ID: from, Kind: graph.KindFunction, FilePath: tc.caller, Language: "typescript"},
						{ID: live, Name: "readFile", Kind: graph.KindFunction, Language: "typescript"},
					}, []*graph.Edge{{From: from, To: stub, Kind: graph.EdgeCalls, FilePath: tc.caller, Line: 2, Meta: map[string]any{graph.RebuildJSTSCallMeta: []string{"import", "fs", "*", "readFile"}}}})
					require.NoError(t, runRebuildFrozenMain(ctx, lease, digest, build, census, nil, rebuildTestLinkOptions(t), bound.SkipPlaceholderSources))
					var targets []string
					require.NoError(t, build.RebuildView().VisitEdges(ctx, func(edge *graph.Edge) error {
						if edge.From == from && edge.Kind == graph.EdgeCalls {
							targets = append(targets, edge.To)
						}
						return nil
					}))
					require.Equal(t, []string{tc.want}, targets)
					return nil
				})
			require.NoError(t, err)
		})
	}
}
