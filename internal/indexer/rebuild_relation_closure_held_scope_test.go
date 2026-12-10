package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

func TestRebuildRelationClosureHeldScope(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("checkout build worker is not supported on Windows")
	}
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	exe, err := os.Executable()
	require.NoError(t, err)
	for _, variant := range []string{"mixed-held", "mixed-clear", "live-first", "live-before-held", "relative-held"} {
		t.Run(variant, func(t *testing.T) {
			root, src := rebuildInputFixture(t)
			cfg := config.Default().Index
			cfg.Workers = 2
			cfg.SkipUntrackedAssets = false
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			heldPath := ""
			if variant == "relative-held" {
				// The exact basename makes './held' select a deferred input.
				reg.Register(rebuildDeferredIndexExtractor{languages.NewJSONExtractor()})
				writeRebuildTSAliasFixtureFile(t, root, "held/index.ts", `{"f":1}`)
				writeRebuildTSAliasFixtureFile(t, root, "direct.ts", "import { f } from './held';\nexport function direct() { return f(); }\n")
				writeRebuildTSAliasFixtureFile(t, root, "via_barrel.ts", "import { f } from './barrel';\nexport function viaBarrel() { return f(); }\n")
				writeRebuildTSAliasFixtureFile(t, root, "barrel.ts", `export { f } from './component.vue';`)
				writeRebuildTSAliasFixtureFile(t, root, "component.vue", `<script lang="ts">export function f() { return 1; }</script>`)
			} else {
				fixture := "mixed-clear"
				if variant == "mixed-held" {
					fixture = "mixed-held"
					heldPath = "first/entry.json"
				}
				require.NoError(t, os.CopyFS(root, os.DirFS(filepath.Join("testdata/p2-link-truth/roster/fixtures", fixture))))
				if variant == "live-first" || variant == "live-before-held" {
					writeRebuildTSAliasFixtureFile(t, root, "first/entry.ts", `export default 1;`)
					second := "keep/entry.ts"
					if variant == "live-before-held" {
						// Distinct path keys keep coarse closure scope out of this control.
						heldPath = "held/settings.json"
						writeRebuildTSAliasFixtureFile(t, root, heldPath, `{"settings":true}`)
						second = heldPath
					}
					writeRebuildTSAliasFixtureFile(t, root, "tsconfig.json", `{
						"compilerOptions": {
							"moduleResolution": "Bundler", "resolveJsonModule": true,
							"paths": {"@source": ["./first/entry.ts", "./`+second+`"]}
						}
					}`)
				}
			}
			idx := New(graph.New(), reg, cfg, zap.NewNop())
			t.Cleanup(idx.Close)
			req := rebuildBuildRequest{
				Root: root, ParseDir: t.TempDir(), ParseLimit: 32 << 20, Incarnation: rebuildTestIncarnation,
				Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"typescript": {1}, "json": {2}},
				Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
				Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
			}
			run := func(t *testing.T, check func(*testing.T, *store_pebble.Snapshot)) {
				t.Helper()
				headDir := filepath.Join(t.TempDir(), "head")
				func() {
					h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
					require.NoError(t, err)
					defer func() { require.NoError(t, h.Close()) }()
					var relations *store_pebble.Snapshot
					defer func() {
						if relations != nil {
							require.NoError(t, relations.Close())
						}
					}()
					err = idx.runRebuildCheckout(t.Context(), src, req, nil, false, exe,
						[]string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), headDir,
						func(ctx context.Context, offer store_pebble.StageTables) error {
							_, err := h.PublishStage(ctx, offer)
							if err == nil && offer.Witness.Stage == store_pebble.StageRelations {
								relations = h.OpenSnapshot()
							}
							return err
						})
					require.NoError(t, err)
					require.NotNil(t, relations, "worker did not publish Relations")
					t.Run("Relations", func(t *testing.T) {
						w, err := relations.Publication()
						require.NoError(t, err)
						require.Equal(t, store_pebble.StageRelations, w.Stage)
						check(t, relations)
					})
				}()
				t.Run("reopened_Search", func(t *testing.T) {
					h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
					require.NoError(t, err)
					defer func() { require.NoError(t, h.Close()) }()
					w, _, err := h.ReconcilePublication(nil)
					require.NoError(t, err)
					require.Equal(t, store_pebble.StageSearch, w.Stage)
					s := h.OpenSnapshot()
					defer func() { require.NoError(t, s.Close()) }()
					check(t, s)
				})
			}
			if variant == "relative-held" {
				req.Recipes["vue"] = rebuildDigest{3}
				run(t, checkRebuildRelativeHeldCalls)
				return
			}
			callerCause, wantImport := "", "keep/entry.ts"
			switch variant {
			case "mixed-held":
				callerCause, wantImport = "ts-alias", "unresolved::import::@source"
			case "live-first", "live-before-held":
				wantImport = "first/entry.ts"
			}
			checkMixed := func(t *testing.T, s *store_pebble.Snapshot) {
				require.NotNil(t, s.GetNode("keep/entry.ts"))
				if heldPath != "" {
					held := s.GetNode(heldPath)
					require.NotNil(t, held)
					require.Equal(t, "json", held.Language)
					var partial *store_pebble.ErrLinksNotAvailable
					require.ErrorAs(t, s.RequireRelationCoverageContext(t.Context(), []string{"json"}, []string{heldPath}), &partial)
					require.Equal(t, []string{"json"}, partial.Languages)
				}
				var imports []string
				for _, e := range s.AllEdges() {
					if e.Kind == graph.EdgeImports && e.FilePath == "caller.ts" && e.Line == 1 {
						imports = append(imports, e.To)
					}
				}
				require.NoError(t, s.ReadError())
				assert.Equal(t, []string{wantImport}, imports, "caller.ts:1 imports")
				checkRebuildHeldScope(t, s, "caller.ts", callerCause)
				checkRebuildHeldScope(t, s, "unrelated.ts", "")
				checkRebuildHeldScopeExactCall(t, s, "unrelated.ts", "neutral.ts::neutral")
			}
			t.Run("initial", func(t *testing.T) { run(t, checkMixed) })
			if variant != "mixed-held" {
				return
			}
			t.Run("save_unrelated", func(t *testing.T) {
				writeRebuildTSAliasFixtureFile(t, root, "unrelated.ts", "// saved\nimport {neutral} from './neutral';\nexport const result = neutral();\n")
				run(t, checkMixed)
			})
			t.Run("save_held_entry", func(t *testing.T) {
				writeRebuildTSAliasFixtureFile(t, root, "first/entry.json", `{"neutral":"same name as the exact relative call"}`)
				run(t, checkMixed)
			})
			t.Run("full_rebuild", func(t *testing.T) {
				req.ParseDir = t.TempDir()
				run(t, checkMixed)
			})
			t.Run("nested_controls", func(t *testing.T) {
				writeRebuildTSAliasFixtureFile(t, root, "app/caller.ts", "import value from '@source';\nexport const selected = value;\n")
				writeRebuildTSAliasFixtureFile(t, root, "app/unrelated.ts", "import value from '@source-other';\nimport {neutral} from '../neutral';\nexport const result = neutral();\n")
				// A script's bare call to a variable can still take the weak value-callee fallback.
				writeRebuildTSAliasFixtureFile(t, root, "app/weak.ts", "const valueCall = function () {};\nfunction run() { valueCall(); }\n")
				run(t, func(t *testing.T, s *store_pebble.Snapshot) {
					checkMixed(t, s)
					checkRebuildHeldScope(t, s, "app/caller.ts", "ts-alias")
					checkRebuildHeldScope(t, s, "app/unrelated.ts", "")
					checkRebuildHeldScopeExactCall(t, s, "app/unrelated.ts", "neutral.ts::neutral")
					checkRebuildHeldScope(t, s, "app/weak.ts", "held-scope")
					weak := rebuildHeldScopeFileCall(t, s, "app/weak.ts")
					assert.True(t, weak.To == "app/weak.ts::valueCall" && weak.Origin == graph.OriginASTInferred && weak.Meta["resolution"] == "value_callee" ||
						weak.To == "unresolved::valueCall" && weak.Meta["guard_reverted"] == true,
						"expected weak fallback or guard revert, got %s (%s): %v", weak.To, weak.Origin, weak.Meta)
				})
			})
		})
	}
}

func checkRebuildRelativeHeldCalls(t *testing.T, s *store_pebble.Snapshot) {
	t.Helper()
	for _, tc := range []struct {
		name, file, module, heldFile, deferred string
	}{
		{"direct_held_target", "direct.ts", "./held", "held/index.ts", "json"},
		{"unresolved_behind_barrel", "via_barrel.ts", "./barrel", "component.vue", "vue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotNil(t, s.GetNode(tc.file))
			held := s.GetNode(tc.heldFile)
			require.NotNil(t, held)
			require.Equal(t, tc.deferred, held.Language)
			call := rebuildHeldScopeFileCall(t, s, tc.file)
			assert.Equal(t, "unresolved::f", call.To)
			assert.Equal(t, []string{"import", tc.module, "f", ""}, call.Meta[graph.RebuildJSTSCallMeta])
			// A specific held-endpoint receipt subsumes the coarse held-scope row.
			// Only walking the re-export sees the held endpoint for via_barrel.ts.
			var partial *store_pebble.ErrLinksNotAvailable
			require.ErrorAs(t, s.RequireRelationCoverageContext(t.Context(), []string{"typescript"}, []string{tc.file}), &partial)
			assert.Equal(t, []string{tc.deferred}, partial.Languages)
			require.Len(t, partial.Affected, 1)
			scope := partial.Affected[0]
			assert.Positive(t, scope.Count)
			assert.Equal(t, store_pebble.RebuildIsolationAffectedScope{
				FilePath: tc.file, SupportedLanguage: "typescript", DeferredLanguage: tc.deferred, Cause: "held-endpoint", Count: scope.Count,
			}, scope)
		})
	}
}

func checkRebuildHeldScope(t *testing.T, s *store_pebble.Snapshot, file, cause string) {
	t.Helper()
	require.NotNil(t, s.GetNode(file), file)
	var partial *store_pebble.ErrLinksNotAvailable
	err := s.RequireRelationCoverageContext(t.Context(), []string{"typescript"}, []string{file})
	if cause == "" {
		if !assert.NoError(t, err, file) {
			assert.ErrorAs(t, err, &partial, file)
		}
		return
	}
	if assert.ErrorAs(t, err, &partial, file) {
		assert.Equal(t, []string{"json"}, partial.Languages, file)
		assert.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{
			FilePath: file, SupportedLanguage: "typescript", DeferredLanguage: "json", Cause: cause, Count: 1,
		}}, partial.Affected, file)
	}
}

func checkRebuildHeldScopeExactCall(t *testing.T, s *store_pebble.Snapshot, file, target string) {
	t.Helper()
	call := rebuildHeldScopeFileCall(t, s, file)
	assert.Equal(t, target, call.To, file)
	assert.Equal(t, graph.OriginASTResolved, call.Origin, file)
	assert.Equal(t, "import_closure", call.Meta["resolution"], file)
}

func rebuildHeldScopeFileCall(t *testing.T, s *store_pebble.Snapshot, file string) *graph.Edge {
	t.Helper()
	var calls []*graph.Edge
	for _, e := range s.AllEdges() {
		if e.Kind == graph.EdgeCalls && e.FilePath == file {
			calls = append(calls, e)
		}
	}
	require.NoError(t, s.ReadError())
	require.Len(t, calls, 1, file)
	return calls[0]
}
