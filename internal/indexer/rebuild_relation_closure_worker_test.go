package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// Exercise the actual checkout child and its published coverage. No mocked
// projection rules: these check the cut, native observers and closure finish.
func TestRebuildRelationClosureWorker(t *testing.T) {
	const vuexHeld = `<script lang="ts">
const store = new Vuex.Store({
  modules: {
    auth: {
      namespaced: true,
      actions: { login() {} },
    },
  },
});
</script>`
	// The extractor admits dispatch sites only in files with a Vuex config.
	const vuexCaller = `const local = new Vuex.Store({ mutations: {} });
function caller() { this.$store.dispatch('auth/login'); }
`
	const vuexLive = `const store = new Vuex.Store({
  modules: {
    auth: {
      namespaced: true,
      actions: { login() {} },
    },
  },
});`
	type pair struct {
		file, supported, deferred string
	}
	type edgeOutcome struct {
		kind                 graph.EdgeKind
		from, native, frozen string
	}
	for _, tc := range []struct {
		name          string
		files         map[string]string
		coarse        []pair // no other observer should subsume these triples
		affected      []pair // an exact observer may already label these triples
		complete      []string
		outcomes      []edgeOutcome
		deferredIndex bool // exact basename owned by a deferred extractor
		typedReceipt  bool // stock TS free functions do not stamp return_type
	}{
		{
			name: "held typed use behind barrel and other native lookup kinds",
			files: map[string]string{
				"Foo.vue": `<script lang="ts">
import { User } from './barrel';
const u: User = loadUser();
function visit(x: any) { x.run(); useStore(); new Api(); new WrongKind(); }
</script>`,
				"barrel.ts":     `export { User } from './types/user';`,
				"types/user.ts": `export interface User { name: string }`,
				"run.ts":        `export function run() {}`,
				"getter.ts":     `export const useStore = 1;`,
				"api.ts":        `export class Api {}`,
				"wrong.ts":      `export function WrongKind() {}`,
			},
			coarse: []pair{
				{"types/user.ts", "typescript", "vue"},
				{"run.ts", "typescript", "vue"},
				{"getter.ts", "typescript", "vue"},
				{"api.ts", "typescript", "vue"},
				{"wrong.ts", "typescript", "vue"},
			},
		},
		{
			name: "unclassified caller and classified negative control",
			files: map[string]string{
				"held.sh":  "#!/bin/bash\nlaunch_shell() { shellCall; }\n",
				"held.py":  "def launch_python():\n    shellCall()\n",
				"shell.ts": `export function shellCall() {}`,
			},
			coarse: []pair{{"shell.ts", "typescript", "bash"}},
		},
		{
			name: "relative directory includes a held candidate",
			files: map[string]string{
				"importer.ts":        `import './widgets';`,
				"widgets/Button.vue": `<template><div /></template>`,
				"widgets/util.js":    `export function utility() {}`,
			},
			coarse:   []pair{{"widgets/util.js", "javascript", "vue"}},
			affected: []pair{{"importer.ts", "typescript", "vue"}},
		},
		{
			name: "held-only relative folder ends external",
			files: map[string]string{
				// Native's last-component index excludes one-component directories.
				"app/importer.ts":        `import './widgets';`,
				"app/widgets/Button.vue": `<template><div /></template>`,
			},
			affected: []pair{{"app/importer.ts", "typescript", "vue"}},
			outcomes: []edgeOutcome{{graph.EdgeImports, "app/importer.ts", "app/widgets/Button.vue", "external::./widgets"}},
		},
		{
			name:          "bare package has only a held entry file",
			deferredIndex: true,
			files: map[string]string{
				"importer.ts":      `import 'pkg';`,
				"lib/pkg/index.ts": `{}`,
			},
			affected: []pair{{"importer.ts", "typescript", "json"}},
			outcomes: []edgeOutcome{{graph.EdgeImports, "importer.ts", "lib/pkg/index.ts", "external::pkg"}},
		},
		{
			// A class method can be elected by the bare-name fallback without
			// entering the unsupported top-level web import-evidence tier.
			name: "JSON-first alias changes the import and weak call",
			files: map[string]string{
				"app/importer.ts": `import 'pkg';
export function caller() { directoryCall(); }`,
				"jsconfig.json":     `{"compilerOptions":{"paths":{"pkg":["first/entry.json","keep/entry.ts"]}}}`,
				"first/entry.json":  `{}`,
				"keep/entry.ts":     `export const selected = 1;`,
				"lib/pkg/index.ts":  `export const nativeEntry = 1;`,
				"lib/pkg/helper.ts": `export class DirectoryHelper { directoryCall() {} }`,
			},
			affected: []pair{
				{"app/importer.ts", "typescript", "json"},
				{"keep/entry.ts", "typescript", "json"},
				{"lib/pkg/index.ts", "typescript", "json"},
				{"lib/pkg/helper.ts", "typescript", "json"},
			},
			outcomes: []edgeOutcome{
				{graph.EdgeImports, "app/importer.ts", "lib/pkg/index.ts", "unresolved::import::pkg"},
				// The native-only bare method bind: accepted known-wrong for now; a later
				// link-accuracy change must fix or withhold it.
				{graph.EdgeCalls, "app/importer.ts::caller", "lib/pkg/helper.ts::DirectoryHelper.directoryCall", "unresolved::directoryCall"},
			},
		},
		{
			name: "live barrel re-exports a held component",
			files: map[string]string{
				"ui/caller.ts": `import '../lib';
export function caller() { componentCall(); }`,
				"lib/index.ts":          `export { default as Foo } from '../components/Foo.vue';`,
				"components/Foo.vue":    `<template><div /></template>`,
				"components/helpers.ts": `export class ComponentHelper { componentCall() {} }`,
			},
			affected: []pair{
				{"ui/caller.ts", "typescript", "vue"},
				{"components/helpers.ts", "typescript", "vue"},
			},
			outcomes: []edgeOutcome{
				{graph.EdgeCalls, "ui/caller.ts::caller", "components/helpers.ts::ComponentHelper.componentCall", "unresolved::componentCall"},
			},
		},
		{
			name:   "live Vuex dispatch only held action",
			files:  map[string]string{"App.vue": vuexHeld, "dispatch.ts": vuexCaller},
			coarse: []pair{{"dispatch.ts", "typescript", "vue"}},
		},
		{
			name:  "live Vuex dispatch live and held actions",
			files: map[string]string{"App.vue": vuexHeld, "dispatch.ts": vuexCaller, "actions.ts": vuexLive},
			coarse: []pair{
				{"dispatch.ts", "typescript", "vue"},
				{"actions.ts", "typescript", "vue"},
			},
		},
		{
			name:         "held factory return reaches a live method",
			typedReceipt: true,
			files: map[string]string{
				"Foo.vue":  `<script lang="ts">export function useStore() { throw Error(); }</script>`,
				"a.ts":     `export function caller() { useStore().run(); }`,
				"store.ts": `export class Store { run() {} another() {} }`,
			},
			coarse:   []pair{{"store.ts", "typescript", "vue"}},
			affected: []pair{{"a.ts", "typescript", "vue"}},
		},
		{
			name: "held factory without return does not reach live method",
			files: map[string]string{
				"Foo.vue":  `<script lang="ts">export function useStore() { throw Error(); }</script>`,
				"a.ts":     `export function caller() { useStore().run(); }`,
				"store.ts": `export class Store { run() {} another() {} }`,
			},
			complete: []string{"store.ts"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, src := rebuildInputFixture(t)
			for file, data := range tc.files {
				writeRebuildTSAliasFixtureFile(t, root, file, data)
			}
			writeRebuildTSAliasFixtureFile(t, root, "unrelated.ts", `export function unrelatedControl() {}`)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cfg := config.Default().Index
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			if tc.deferredIndex {
				// The owner admits index.ts as JSON by exact basename. The
				// child uses the registered JSON extractor for that input ID.
				reg.Register(rebuildDeferredIndexExtractor{languages.NewJSONExtractor()})
				lang, ok := reg.DetectLanguage("lib/pkg/index.ts")
				require.True(t, ok)
				require.Equal(t, "json", lang)
			}
			if _, ok := tc.files["held.sh"]; ok {
				for _, file := range []string{"held.sh", "held.py"} {
					lang, ok := reg.DetectLanguage(file)
					require.True(t, ok, file)
					ext, ok := reg.GetByLanguage(lang)
					require.True(t, ok, lang)
					res, err := ext.Extract(file, []byte(tc.files[file]))
					require.NoError(t, err)
					require.True(t, slices.ContainsFunc(res.Edges, func(e *graph.Edge) bool {
						return e.Kind == graph.EdgeCalls && e.To == "unresolved::shellCall"
					}), file+": extractor did not emit the call")
				}
			}
			if _, ok := tc.files["barrel.ts"]; ok {
				res, err := languages.NewVueExtractor().Extract("Foo.vue", []byte(tc.files["Foo.vue"]))
				require.NoError(t, err)
				for _, want := range []struct {
					kind graph.EdgeKind
					to   string
				}{
					{graph.EdgeTypedAs, "unresolved::User"},
					{graph.EdgeCalls, "unresolved::*.run"},
					{graph.EdgeCalls, "unresolved::useStore"},
					{graph.EdgeInstantiates, "unresolved::Api"},
					{graph.EdgeInstantiates, "unresolved::WrongKind"},
				} {
					require.True(t, slices.ContainsFunc(res.Edges, func(e *graph.Edge) bool {
						return e.Kind == want.kind && e.To == want.to
					}), "extractor did not emit %s to %s", want.kind, want.to)
				}
			}
			if _, ok := tc.files["App.vue"]; ok {
				for _, file := range []string{"App.vue", "actions.ts"} {
					data, ok := tc.files[file]
					if !ok {
						continue
					}
					var ext parser.Extractor = languages.NewTypeScriptExtractor()
					if file == "App.vue" {
						ext = languages.NewVueExtractor()
					}
					res, err := ext.Extract(file, []byte(data))
					require.NoError(t, err)
					require.True(t, slices.ContainsFunc(res.Nodes, func(n *graph.Node) bool {
						return n.Meta["vuex_action"] == "login" && n.Meta["vuex_namespace"] == "auth" && n.Meta["vuex_kind"] == "action"
					}), file+": extractor did not tag the action")
				}
				res, err := languages.NewTypeScriptExtractor().Extract("dispatch.ts", []byte(tc.files["dispatch.ts"]))
				require.NoError(t, err)
				require.True(t, slices.ContainsFunc(res.Edges, func(e *graph.Edge) bool {
					return e.Kind == graph.EdgeCalls && e.To == "unresolved::*.login" && e.Meta["via"] == "vuex-dispatch" &&
						e.Meta["vuex_key"] == "auth/login" && e.Meta["vuex_kind"] == "action"
				}), "extractor did not stamp dispatch placeholder")
			}
			if len(tc.outcomes) != 0 {
				t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "0")
			}
			idx := New(graph.New(), reg, cfg, zap.NewNop())
			t.Cleanup(idx.Close)
			req := rebuildBuildRequest{
				Root: root, ParseDir: t.TempDir(), ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
				Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{
					"typescript": {1}, "javascript": {2}, "vue": {3}, "bash": {4}, "python": {5}, "json": {6},
				},
				Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
				Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
			}

			var factoryID string
			if _, ok := tc.files["a.ts"]; ok {
				// The stock extractor does not stamp return_type on a free TS
				// function or receiver_expr for a one-segment factory receiver.
				// Seed those conditional facts in the checked cache, preserving
				// the remaining native extraction. No direct return edge to
				// Store: a name join would conceal a broken typed-chain closure.
				idx.installRebuildParsePolicy(req.Policy)
				idx.SetRootPath(root)
				store := rebuildParseStore{dir: req.ParseDir, limit: req.ParseLimit}
				for _, file := range []string{"Foo.vue", "a.ts"} {
					lang := "vue"
					var ext parser.Extractor = languages.NewVueExtractor()
					if file == "a.ts" {
						lang, ext = "typescript", languages.NewTypeScriptExtractor()
					}
					input, raw, err := readRebuildInput(ctx, src, file, lang, int64(req.Bounds.FileBytes))
					require.NoError(t, err)
					base, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, file, ext, raw, raw)
					require.NoError(t, err)
					found := false
					if file == "Foo.vue" {
						for _, n := range base.Nodes {
							if n.Kind == graph.KindFunction && n.Name == "useStore" {
								require.Equal(t, "vue", n.Language)
								if tc.typedReceipt {
									n.Meta["return_type"] = "Store"
								} else {
									require.Empty(t, n.Meta["return_type"])
								}
								factoryID = n.ID
								found = true
							}
						}
					} else {
						for _, e := range base.Edges {
							if e.Kind == graph.EdgeCalls && e.To == "unresolved::*.run" {
								if e.Meta == nil {
									e.Meta = map[string]any{}
								}
								e.Meta["receiver_expr"] = "useStore()"
								found = true
							}
						}
						if !found {
							for _, n := range base.Nodes {
								if n.Kind == graph.KindFunction && n.Name == "caller" {
									base.Edges = append(base.Edges, &graph.Edge{
										From: n.ID, To: "unresolved::*.run", Kind: graph.EdgeCalls, FilePath: file, Line: n.StartLine,
										Meta: map[string]any{"receiver_expr": "useStore()"},
									})
									found = true
								}
							}
						}
					}
					require.True(t, found, "conditional receipt shape missing for %s", file)
					payload, err := store_pebble.EncodeContractParseFacts(base, facts)
					require.NoError(t, err)
					require.NoError(t, store.write(input.parseKey(idx.rebuildExtractorRecipe(req.Recipes[lang], input)), payload))
				}
			}
			headDir := filepath.Join(t.TempDir(), "head")
			h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, h.Close()) })
			t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
			exe, err := os.Executable()
			require.NoError(t, err)
			var stages []store_pebble.Stage
			weakBinds := make(map[edgeOutcome][]store_pebble.Stage)
			checkWeakBinds := slices.ContainsFunc(tc.outcomes, func(want edgeOutcome) bool { return want.kind == graph.EdgeCalls })
			err = idx.runRebuildCheckout(ctx, src, req, nil, false,
				exe, []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), headDir,
				func(ctx context.Context, offer store_pebble.StageTables) error {
					stages = append(stages, offer.Witness.Stage)
					_, err := h.PublishStage(ctx, offer)
					if err == nil && checkWeakBinds {
						cut := h.OpenSnapshot()
						for _, want := range tc.outcomes {
							if want.kind == graph.EdgeCalls && slices.ContainsFunc(cut.GetOutEdges(want.from), func(e *graph.Edge) bool {
								return e.Kind == graph.EdgeCalls && e.To == want.native
							}) {
								weakBinds[want] = append(weakBinds[want], offer.Witness.Stage)
							}
						}
						err = cut.Close()
					}
					return err
				})
			if runtime.GOOS == "windows" {
				require.ErrorIs(t, err, errors.ErrUnsupported)
				require.Empty(t, stages)
				_, _, err = h.ReconcilePublication(nil)
				require.ErrorIs(t, err, store_pebble.ErrNotPublished)
				return
			}
			require.NoError(t, err)
			wantStages := store_pebble.CoreStages()
			require.Equal(t, wantStages[:], stages)
			s := h.OpenSnapshot()
			defer func() { require.NoError(t, s.Close()) }()
			require.NoError(t, s.RequireStage(store_pebble.StageSearch))
			if tc.deferredIndex {
				entry := s.GetNode("lib/pkg/index.ts")
				require.NotNil(t, entry)
				require.Equal(t, "json", entry.Language)
			}
			if len(tc.outcomes) != 0 {
				nativeIdx := New(graph.New(), reg, cfg, zap.NewNop())
				t.Cleanup(nativeIdx.Close)
				_, err := nativeIdx.IndexCtx(ctx, root)
				require.NoError(t, err)
				native := nativeIdx.Graph()
				for _, want := range tc.outcomes {
					targets := func(edges []*graph.Edge) []string {
						var found []string
						for _, e := range edges {
							if e.Kind == want.kind {
								found = append(found, e.To)
							}
						}
						return found
					}
					require.Equal(t, []string{want.native}, targets(native.GetOutEdges(want.from)), "native: %s", want.from)
					require.Equal(t, []string{want.frozen}, targets(s.GetOutEdges(want.from)), "frozen: %s", want.from)
					if want.kind == graph.EdgeCalls {
						require.True(t, slices.ContainsFunc(native.GetOutEdges(want.from), func(e *graph.Edge) bool {
							return e.Kind == graph.EdgeCalls && e.To == want.native && e.Origin == graph.OriginTextMatched
						}), "native did not keep the weak bind: %s", want.from)
						// The closure (ec4daf0a0) withholds the bare method guess. No
						// published cut may show the candidate, even transiently.
						require.Empty(t, weakBinds[want], "published weak bind: %s", want.from)
						// The closure never bound it, so the guard had nothing to revert.
						// The flag's only consumer is Go-only (cross_repo.go:949-953).
						for _, e := range s.GetOutEdges(want.from) {
							if e.Kind == graph.EdgeCalls && e.To == want.frozen {
								require.NotContains(t, e.Meta, "guard_reverted", "unexpected guard revert: %s", want.from)
							}
						}
					}
				}
			}
			if factoryID != "" {
				factory := s.GetNode(factoryID)
				require.NotNil(t, factory)
				if tc.typedReceipt {
					require.Equal(t, "Store", factory.Meta["return_type"], "worker did not replay conditional receipt")
				} else {
					require.Empty(t, factory.Meta["return_type"])
				}
			}
			for file := range tc.files {
				require.NotNil(t, s.GetNode(file), "fixture file missing: %s", file)
			}
			for _, want := range tc.coarse {
				var missing *store_pebble.ErrLinksNotAvailable
				require.ErrorAs(t, s.RequireRelationCoverageContext(ctx, []string{want.supported}, []string{want.file}), &missing, want.file)
				require.Equal(t, []string{want.deferred}, missing.Languages, want.file)
				require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{
					FilePath: want.file, SupportedLanguage: want.supported, DeferredLanguage: want.deferred, Cause: "held-scope", Count: 1,
				}}, missing.Affected)
			}
			for _, want := range tc.affected {
				var missing *store_pebble.ErrLinksNotAvailable
				require.ErrorAs(t, s.RequireRelationCoverageContext(ctx, []string{want.supported}, []string{want.file}), &missing, want.file)
				require.Equal(t, []string{want.deferred}, missing.Languages, want.file)
				require.NotEmpty(t, missing.Affected, want.file)
				for _, scope := range missing.Affected {
					require.Equal(t, want.file, scope.FilePath)
					require.Equal(t, want.supported, scope.SupportedLanguage)
					require.Equal(t, want.deferred, scope.DeferredLanguage)
				}
			}
			for _, file := range tc.complete {
				require.NoError(t, s.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{file}), file)
			}
			require.NotNil(t, s.GetNode("unrelated.ts"))
			require.NoError(t, s.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{"unrelated.ts"}))
		})
	}
}
