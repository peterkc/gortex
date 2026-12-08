package resolver

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/parser/tsalias"
)

func TestRebuildJSTSBindings(t *testing.T) {
	// Each case pins the declaration identity rather than a name-only match.
	for _, tt := range []struct {
		name, caller, source, want string
		files                      map[string]string
	}{
		{"directNamed", "app/use.ts", "import { F } from '../lib/f.js';\nF();", "lib/f.ts::F", map[string]string{"lib/f.ts": "export function F() {}", "app/decoy.ts": "export function F() {}"}},
		{"namedAlias", "app/use.ts", "import { F as Call } from '../lib/f';\nCall();", "lib/f.ts::F", map[string]string{"lib/f.ts": "export function F() {}; export function Call() {}"}},
		{"aliasNoNameCandidate", "app/use.ts", "import { F as Call } from '../lib/f';\nCall();", "lib/f.ts::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"barrel", "app/use.ts", "import { F } from '../lib/index.js';\nF();", "lib/f.ts::F", map[string]string{"lib/index.ts": "export * from './a'; export * from './b';", "lib/a.ts": "export { F } from './f';", "lib/b.ts": "export * from './f';", "lib/f.ts": "export function F() {}"}},
		{"renamedBarrel", "app/use.ts", "import { Public as Call } from '../lib/index';\nCall();", "lib/f.ts::F", map[string]string{"lib/index.ts": "export { Mid as Public } from './mid';", "lib/mid.ts": "export { F as Mid } from './f';", "lib/f.ts": "export function F() {}"}},
		{"localReexport", "app/use.ts", "import { Public } from '../lib/index';\nPublic();", "lib/f.ts::F", map[string]string{"lib/index.ts": "import { F as Local } from './f'; export { Local as Public };", "lib/f.ts": "export function F() {}"}},
		{"explicitBeatsStar", "app/use.ts", "import { F } from '../lib/index';\nF();", "lib/f.ts::F", map[string]string{"lib/index.ts": "export * from './other'; export { F } from './f';", "lib/f.ts": "export function F() {}", "lib/other.ts": "export function F() {}"}},
		{"default", "app/use.ts", "import Call from '../lib/f';\nCall();", "lib/f.ts::F", map[string]string{"lib/f.ts": "export default function F() {}"}},
		{"defaultReexport", "app/use.ts", "import { Call } from '../lib/index';\nCall();", "lib/f.ts::F", map[string]string{"lib/index.ts": "export { default as Call } from './f';", "lib/f.ts": "export default function F() {}"}},
		{"namespaceTS", "app/use.ts", "import * as ns from '../lib/f';\nns.F();", "lib/f.ts::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"namespaceJS", "app/use.js", "import * as ns from '../lib/f.js';\nns.F();", "lib/f.js::F", map[string]string{"lib/f.js": "export function F() {}"}},
		{"namespaceReexport", "app/use.ts", "import { ns } from '../lib/index';\nns.F();", "lib/f.ts::F", map[string]string{"lib/index.ts": "export * as ns from './f';", "lib/f.ts": "export function F() {}"}},
		{"localHigher", "app/use.ts", "import { G } from '../lib/f';\nfunction F() {}\nF();", "app/use.ts::F", map[string]string{"lib/f.ts": "export function F() {}; export function G() {}"}},
		{"unrelatedNamed", "app/use.ts", "import { G } from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}; export function G() {}"}},
		{"sideEffect", "app/use.ts", "import '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"namespaceBare", "app/use.ts", "import * as ns from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"typeOnly", "app/use.ts", "import type { F } from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"inlineType", "app/use.ts", "import { type F, G } from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}; export function G() {}"}},
		{"typeExport", "app/use.ts", "import { F } from '../lib/index';\nF();", "unresolved::F", map[string]string{"lib/index.ts": "export type { F } from './f';", "lib/f.ts": "export function F() {}"}},
		{"nativeValueAmbiguity", "app/use.ts", "import { F } from '../lib/a'; import { H } from '../lib/b';\nF();", "unresolved::F", map[string]string{"lib/a.ts": "type Make = () => number; const impl = () => 1; export const F = impl as Make;", "lib/b.ts": "type Make = () => number; const impl = () => 2; export const F = impl as Make; export const H = 1;"}},
		{"ambiguousStars", "app/use.ts", "import { F } from '../lib/index';\nF();", "unresolved::F", map[string]string{"lib/index.ts": "export * from './one'; export * from './two';", "lib/one.ts": "export function F() {}", "lib/two.ts": "export function F() {}"}},
		{"renameCycle", "app/use.ts", "import { F } from '../lib/a';\nF();", "lib/a.ts::Leaf", map[string]string{"lib/a.ts": "export { G as F } from './b'; export function Leaf() {};", "lib/b.ts": "export { Leaf as G } from './a';"}},
		{"pureCycle", "app/use.ts", "import { F } from '../lib/a';\nF();", "unresolved::F", map[string]string{"lib/a.ts": "export { F } from './b';", "lib/b.ts": "export { F } from './a';"}},
		{"missing", "app/use.ts", "import { F } from '../lib/missing';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"private", "app/use.ts", "import { F } from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "function F() {} export {};"}},
		{"starDefault", "app/use.ts", "import Call from '../lib/index';\nCall();", "unresolved::Call", map[string]string{"lib/index.ts": "export * from './f';", "lib/f.ts": "export default function Call() {}"}},
		{"nestedFirstThenExported", "app/use.ts", "import { F } from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "function outer() {\n  function F() { return 1; }\n  return F();\n}\nexport function F() { return 2; }"}},
		{"nestedCollision", "app/use.ts", "import { F } from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "function outer() {\n  function F() { return 1; }\n  return F();\n}\nconst api = { F: () => 2 };\nconst { F } = api;\nexport { F };"}},
		{"nestedSameLine", "app/use.ts", "import { F } from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "function outer() { function F() {} } export function F() {}"}},
		{"jsAndTsSibling", "app/use.ts", "import { F } from '../lib/f.js';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() { return 1; }", "lib/f.js": "export function F() { return 2; }"}},
		{"relativeExternMiss", "app/use.ts", "import * as ns from '../lib/u';\nns.F();", "unresolved::extern::../lib/u::F", map[string]string{"lib/u.ts": "export * from 'outside';", "decoys/u/rogue.ts": "export function F() {}"}},
		{"relativeRootMissDecoy", "app/use.ts", "import * as ns from '../lib/u';\nns.F();", "unresolved::extern::../lib/u::F", map[string]string{"decoys/u/rogue.ts": "export function F() {}"}},
		{"relativeRootMissNoDecoy", "app/use.ts", "import * as ns from '../lib/u';\nns.F();", "unresolved::extern::../lib/u::F", map[string]string{}},
		{"externNamespace", "app/use.ts", "import * as io from 'fs';\nio.readFile();", "stdlib::fs::readFile", map[string]string{"fs.d.ts": "declare module 'fs' { export function readFile(): void; }"}},
		{"externDefault", "app/use.ts", "import fs from 'fs';\nfs.readFile();", "stdlib::fs::readFile", map[string]string{"fs.d.ts": "declare module 'fs' { const fs: { readFile(): void }; export default fs; }"}},
		{"parseErrorNoImport", "app/use.ts", "export {};\nfunction local() {}\nlocal();\nconst bad = ;", "app/use.ts::local", map[string]string{"lib/f.ts": "export function local() {}"}},
		{"evalLocal", "app/use.ts", "export {};\nfunction local() {}\nlocal();\nconst evaluate = eval;", "app/use.ts::local", map[string]string{"lib/f.ts": "export function local() {}"}},
		{"vueValueAmbiguity", "app/use.ts", "import Comp from './Comp.vue'; import { F } from '../lib/f';\nF();", "lib/f.ts::F", map[string]string{"lib/f.ts": "type Make = () => number; const impl = () => 1; export const F = impl as Make;"}},
		{"overloadExport", "app/use.ts", "import { F } from '../lib/f';\nF('x');", "lib/f.ts::F", map[string]string{"lib/f.ts": "export function F(a: string): void;\nexport function F(a: number): void;\nexport function F(a: any) { return a; }"}},
		{"duplicateDeclaration", "app/use.ts", "import { F } from '../lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() { return 1; } export function F() { return 2; }"}},
		{"vueNamedImport", "app/use.ts", "import { F } from './Comp.vue';\nF();", "unresolved::F", map[string]string{"app/Comp.vue": "<script lang=\"ts\">export function F() {}</script>"}},
		{"vueStarBarrel", "app/use.ts", "import { F } from './barrel';\nF();", "unresolved::F", map[string]string{"app/barrel.ts": "export * from './Comp.vue';", "app/Comp.vue": "<script lang=\"ts\">export function F() {}</script>"}},
		{"valueAmbigViaJsSibling", "app/use.ts", "import { x } from '../lib/a'; import { other } from '../lib/c.js';\nx();", "lib/a.ts::x", map[string]string{"lib/a.ts": "const impl = () => 1; export const x = impl as () => number;", "lib/c.ts": "export const other = 1; export const x = 2;", "lib/c.js": "export const other = 1;"}},
		{"ordinaryObjectMember", "app/use.ts", "import { api } from '../lib/f';\napi.F();", "unresolved::*.F", map[string]string{"lib/f.ts": "export const api = { F() {} }; export function F() {}"}},
		{"bareExportedNamespace", "app/use.ts", "import { ns } from '../lib/index';\nns();", "unresolved::ns", map[string]string{"lib/index.ts": "export * as ns from './f';", "lib/f.ts": "export function ns() {}"}},
		{"workspace", "app/use.ts", "import { F } from '@scope/pkg';\nF();", "unresolved::F", map[string]string{"packages/pkg/src/index.ts": "export function F() {}"}},
		{"provedExactAlias", "app/use.ts", "import { F as Call } from '@lib/exact';\nCall();", "lib/f.ts::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"provedWildcardAlias", "app/use.ts", "import * as ns from '@lib/f';\nns.F();", "lib/f.ts::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"localAlias", "app/use.ts", "import { F } from '@lib/f';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"exactTsAlias", "app/use.ts", "import { F } from '@lib/exact';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"extensionlessAlias", "app/use.ts", "import { F } from '@lib/exact';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"fallbackAlias", "app/use.ts", "import { F } from '@lib/exact';\nF();", "unresolved::F", map[string]string{"lib/f.ts": "export function F() {}"}},
		{"adversarialCoScope", "app/use.ts", "import { F } from '@lib/exact';\nF();", "unresolved::F", map[string]string{"lib/real.ts": "export function F() { return 123; }", "lib/decoy.ts": "export function F() { return 'wrong'; }", "other.js": "export {};"}},
		{"baseURLOnly", "app/use.ts", "import { F } from '@scope/pkg';\nF();", "unresolved::F", map[string]string{"lib/local/@scope/pkg.ts": "export function F() {}", "packages/pkg/src/index.ts": "export function F() { return 2; }"}},
		{"relativeStemCollision", "app/use.ts", "import { F } from './lib/f';\nF();", "unresolved::F", map[string]string{"app/lib/f.ts": "export function F() {}", "app/lib/f.tsx": "export function F() { return 2; }"}},
		{"aliasNativeMissRewrite", "app/use.ts", "import { F } from '@scope/pkg';\nF();", "unresolved::F", map[string]string{"packages/pkg/src/index.ts": "export function F() {}"}},
		{"aliasNativeMissReceiver", "app/use.ts", "import * as fs from 'fs';\nfs.readFile();", "unresolved::extern::fs::readFile", map[string]string{"fs.d.ts": "declare module 'fs' { export function readFile(): void; }"}},
		{"baseURLBuiltin", "app/use.ts", "import * as fs from 'fs';\nexport function Caller() { return fs.readFile(); }\n", "unresolved::extern::fs::readFile", map[string]string{"lib/fs.ts": "export function readFile() { return 123; }"}},
		{"coScopeBuiltin", "app/use.ts", "import * as fs from 'fs';\nexport function Caller() { return fs.readFile(); }\n", "unresolved::extern::fs::readFile", map[string]string{"other.js": "export {};", "lib/fs.ts": "export function readFile() { return 123; }"}},
		{"primeNodePrefix", "app/use.ts", "import * as ns from 'node:fs';\nexport function Caller() { return ns.readFile(); }\n", "unresolved::extern::node:fs::readFile", map[string]string{}},
		{"scopedColon", "app/use.ts", "import * as ns from '@scope/pkg:sub';\nexport function Caller() { return ns.F(); }\n", "unresolved::extern::@scope/pkg:sub::F", map[string]string{}},
		{"subpathColon", "app/use.ts", "import * as ns from 'a/b:sub';\nexport function Caller() { return ns.F(); }\n", "unresolved::extern::a/b:sub::F", map[string]string{}},
		{"exactTsxAliasAmbiguous", "app/use.ts", "import { F } from '@lib/exact';\nF();\n", "unresolved::F", map[string]string{"lib/f.ts": "export function F() { return 'wrong'; }\n", "lib/f.tsx": "export function F() { return 'right'; }\n"}},
		{"exactTsxAliasUnique", "app/use.ts", "import { F } from '@lib/exact';\nF();\n", "unresolved::F", map[string]string{"lib/f.tsx": "export function F() { return 'right'; }\n"}},
		{"extensionlessAliasAmbiguous", "app/use.ts", "import { F } from '@lib/exact';\nF();\n", "unresolved::F", map[string]string{"lib/f.ts": "export function F() { return 'wrong'; }\n", "lib/f.tsx": "export function F() { return 'right'; }\n"}},
		{"reviewAliasReexport", "app/use.ts", "import { F } from '../lib/barrel';\nF();\n", "unresolved::F", map[string]string{"lib/barrel.ts": "export { F } from '@lib/exact';\n", "lib/f.ts": "export function F() { return 'wrong'; }\n", "lib/f.tsx": "export function F() { return 'right'; }\n"}},
		{"reviewAliasDirectory", "app/use.ts", "import * as fs from 'fs';\nfs.readFile();\n", "unresolved::extern::fs::readFile", map[string]string{"lib/dir.ts": "export function readFile() { return 'right'; }\n", "lib/dir/index.ts": "export function readFile() { return 'wrong'; }\n"}},
		{"reviewAliasEmittedFallback", "app/use.ts", "import { F } from '@lib/exact';\nF();\n", "unresolved::F", map[string]string{"lib/real.ts": "export function F() { return 'right'; }\n", "lib/fallback.ts": "export function F() { return 'wrong'; }\n"}},
		{"reviewAliasCjsDeclaration", "app/use.ts", "import { F } from '@lib/exact';\nF();\n", "unresolved::F", map[string]string{"lib/f.ts": "export function F() { return 'wrong'; }\n", "lib/f.d.cts": "export { F } from './real.cjs';\n", "lib/real.cts": "export function F() { return 'right'; }\n"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sources := maps.Clone(tt.files)
			sources[tt.caller] = tt.source
			aliasName, aliasTargets := "@lib/exact", `["./lib/f.tsx"]`
			moduleMode, resolution := "Node16", "Node16"
			var baseURL string
			switch tt.name {
			case "localAlias", "provedWildcardAlias":
				aliasName, aliasTargets = "@lib/*", `["./lib/*"]`
				moduleMode, resolution = "ESNext", "Bundler"
			case "exactTsAlias", "provedExactAlias":
				aliasTargets = `["./lib/f.ts"]`
			case "extensionlessAlias":
				aliasTargets = `["./lib/f"]`
				moduleMode, resolution = "ESNext", "Bundler"
			case "fallbackAlias":
				aliasTargets = `["./lib/missing.ts", "./lib/f.ts"]`
			case "adversarialCoScope":
				aliasTargets = `["./lib/real.ts"]`
				moduleMode, resolution = "ESNext", "Bundler"
			case "baseURLOnly":
				aliasName, aliasTargets = "", ""
				baseURL = `,"baseUrl":"./lib/local"`
			case "extensionlessAliasAmbiguous":
				aliasTargets = `["./lib/f"]`
			case "aliasNativeMissRewrite":
				aliasName, aliasTargets = "@scope/pkg", `["./lib/missing.ts"]`
			case "baseURLBuiltin":
				aliasName, aliasTargets = "", ""
				baseURL = `,"baseUrl":"./lib"`
			case "coScopeBuiltin":
				aliasName, aliasTargets = "fs", `["./lib/fs.ts"]`
			case "primeNodePrefix", "scopedColon", "subpathColon":
				aliasName, aliasTargets = "*", `["./*"]`
			case "aliasNativeMissReceiver":
				aliasName, aliasTargets = "fs", `["./lib/missing.ts"]`
			case "reviewAliasDirectory":
				aliasName, aliasTargets = "fs", `["./lib/dir"]`
			case "reviewAliasEmittedFallback":
				aliasTargets = `["./lib/real.js", "./lib/fallback.ts"]`
			case "reviewAliasCjsDeclaration":
				aliasTargets = `["./lib/f.cjs"]`
			}
			var paths string
			if aliasName != "" {
				paths = `,"paths":{"` + aliasName + `":` + aliasTargets + `}`
			}
			aliasConfig, err := tsalias.ParseFrozenAliasConfig([]byte(`{"compilerOptions":{"module":"` + moduleMode + `","moduleResolution":"` + resolution + `","jsx":"preserve","noEmit":true,"types":[]` + paths + baseURL + `},"files":["app/use.ts"]}`))
			require.NoError(t, err)
			builtinControl := tt.name == "externNamespace" || tt.name == "externDefault"
			if builtinControl {
				aliasConfig = nil // Genuine builtin controls have no resolver config.
			}
			var jsConfig *tsalias.FrozenAliasConfig
			if tt.name == "adversarialCoScope" {
				jsConfig, err = tsalias.ParseFrozenAliasConfig([]byte(`{"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","paths":{"@lib/exact":["./lib/decoy.ts"]}},"files":["other.js"]}`))
				require.NoError(t, err)
			}
			if tt.name == "coScopeBuiltin" {
				jsConfig, err = tsalias.ParseFrozenAliasConfig([]byte(`{"compilerOptions":{"paths":{"@other":["./other.js"]}},"files":["other.js"]}`))
				require.NoError(t, err)
			}
			config := func(file string) (*tsalias.FrozenAliasConfig, error) {
				if file == "jsconfig.json" {
					return jsConfig, nil
				}
				if file == "tsconfig.json" {
					return aliasConfig, nil
				}
				return nil, nil
			}
			var want []*graph.Edge
			for _, mode := range []string{"batch/raw", "scalar/raw", "batch/settled", "scalar/settled"} {
				t.Run(mode, func(t *testing.T) {
					ctx, build, opts := frontierFixture(t, 0)
					var nodes []*graph.Node
					var rows []*graph.Edge
					for _, file := range slices.Sorted(maps.Keys(sources)) {
						var ext parser.Extractor = languages.NewTypeScriptExtractor()
						if strings.HasSuffix(file, ".js") {
							ext = languages.NewJavaScriptExtractor()
						} else if strings.HasSuffix(file, ".vue") {
							ext = languages.NewVueExtractor()
						}
						res, err := parser.Extract(ext, file, []byte(sources[file]), parser.ExtractionOptions{CaptureBuiltinReceiverFacts: true, CaptureJSTSImportFacts: true})
						require.NoError(t, err)
						nodes, rows = append(nodes, res.Nodes...), append(rows, res.Edges...)
						res.ReleaseTree()
					}
					if tt.name == "vueValueAmbiguity" {
						nodes = append(nodes, &graph.Node{ID: "app/Comp.vue", FilePath: "app/Comp.vue", Language: "vue", Kind: graph.KindFile})
					}
					// A live stdlib endpoint must not hide a config override.
					if builtinControl || tt.name == "baseURLBuiltin" || tt.name == "coScopeBuiltin" {
						nodes = append(nodes, &graph.Node{ID: "stdlib::fs::readFile", Name: "readFile", Kind: graph.KindFunction})
					}
					build.AddBatch(nodes, rows)
					inputs := rebuildMainImportInputs{requireRelativeCallEndpoint: true, jstsReceiverScopeClear: func(string) (bool, error) {
						return aliasConfig == nil && jsConfig == nil, nil
					}, jsts: rebuildJSTSImportInputs{
						pathAlias: func(caller, spec string) (string, string, error) {
							stem, err := tsalias.ResolveFrozenAlias(caller, spec, config, func(file string) (bool, error) {
								_, exists := sources[file]
								return exists, nil
							})
							return string(stem), "", err
						},
						rewriteNpm: func(_ string, spec string) (string, string, error) {
							return strings.ReplaceAll(spec, "@scope/pkg", "../packages/pkg/src/index"), "", nil
						},
					}, dependencyContractsReady: true, workspaceMembership: func(string) (string, error) { return "", nil }, externalNpmDependency: func(string, string) (bool, error) { return false, nil }}
					if tt.name == "provedExactAlias" || tt.name == "provedWildcardAlias" {
						inputs.jstsCallAlias = func(caller, module string) (string, error) {
							if caller == "app/use.ts" && (module == "@lib/exact" || module == "@lib/f") {
								return "lib/f.ts", nil
							}
							return "", nil
						}
					}
					// The two order modes resolve dependency rows in a distinct main
					// round or leave them raw for the same batch as the call.
					if strings.HasSuffix(mode, "settled") {
						require.NoError(t, runRebuildLinkFrontier(ctx, build, opts, func(page []*graph.Edge) ([]*graph.Edge, error) {
							var dependencies []*graph.Edge
							for _, e := range page {
								if e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReExports {
									dependencies = append(dependencies, e)
								}
							}
							return dependencies, nil
						}, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
							f.imports = inputs
							moves, err := reduceRebuildMainPage(ctx, f, page)
							if err != nil {
								return err
							}
							return build.ApplyLinkReindexes(ctx, moves)
						}))
					}
					require.NoError(t, runRebuildLinkFrontier(ctx, build, opts, nil, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
						f.imports = inputs
						var moves []graph.EdgeReindex
						var err error
						if strings.HasPrefix(mode, "scalar") {
							moves, err = scalarRebuildBatchFixture(ctx, f, page)
						} else {
							moves, err = reduceRebuildMainPage(ctx, f, page)
						}
						if err != nil {
							return err
						}
						return build.ApplyLinkReindexes(ctx, moves)
					}))
					var got []*graph.Edge
					require.NoError(t, build.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
						if e.Kind == graph.EdgeCalls && e.FilePath == tt.caller {
							got = append(got, e)
						}
						return nil
					}))
					require.Len(t, got, 1)
					require.Equal(t, tt.want, got[0].To)
					if tt.name == "overloadExport" {
						target, err := build.RebuildView().Node(ctx, got[0].To)
						require.NoError(t, err)
						require.NotNil(t, target)
						require.Equal(t, 3, target.StartLine)
					}
					if strings.HasPrefix(tt.want, "lib/") || strings.HasPrefix(tt.want, "packages/") {
						require.Equal(t, graph.OriginASTResolved, got[0].Origin)
						require.Equal(t, 0.9, got[0].Confidence)
						require.Equal(t, "import_closure", got[0].Meta["resolution"])
					}
					if want == nil {
						want = got
					} else {
						require.Equal(t, want, got)
					}
					checkFrontierScratch(t, opts.ScratchParent)
				})
			}
		})
	}
}

func TestRebuildJSTSClosureRefusesBoundsAndInputErrors(t *testing.T) {
	ctx, build, opts := frontierFixture(t, 0)
	file := func(id string, facts []string) *graph.Node {
		return &graph.Node{ID: id, FilePath: id, Language: "typescript", Kind: graph.KindFile, Meta: map[string]any{graph.RebuildJSTSModuleMeta: facts}}
	}
	oversized := []string{"module"}
	for i := 0; i < rebuildJSTSClosureRows; i++ {
		name := fmt.Sprintf("f%d", i)
		oversized = append(oversized, name, "", name, "1")
	}
	build.AddBatch([]*graph.Node{file("use.ts", []string{"module"}), file("many.ts", oversized)}, []*graph.Edge{
		{From: "use.ts", To: "unresolved::f", Kind: graph.EdgeCalls, FilePath: "use.ts", Meta: map[string]any{graph.RebuildJSTSCallMeta: []string{"import", "./many", "f", ""}}},
	})
	before := rebuildFnPointerSaved(t, build)
	err := runRebuildMain(ctx, build, opts, false, RebuildMainInputs{})
	require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	require.Equal(t, before, rebuildFnPointerSaved(t, build))
	checkFrontierScratch(t, opts.ScratchParent)

	ctx, other, opts := frontierFixture(t, 0)
	other.AddBatch([]*graph.Node{file("use.ts", []string{"module"})}, []*graph.Edge{
		{From: "use.ts", To: "unresolved::f", Kind: graph.EdgeCalls, FilePath: "use.ts", Meta: map[string]any{graph.RebuildJSTSCallMeta: []string{"import", "bad", "f", ""}}},
	})
	before = rebuildFnPointerSaved(t, other)
	reject := errors.New("missing frozen path input")
	err = runRebuildMain(ctx, other, opts, false, RebuildMainInputs{PathAlias: func(string, string) (string, string, error) { return "", "", reject }})
	require.ErrorIs(t, err, reject)
	require.Equal(t, before, rebuildFnPointerSaved(t, other))
	checkFrontierScratch(t, opts.ScratchParent)
}

func TestRebuildJSTSClosureLargeBarrel(t *testing.T) {
	t.Run("function", func(t *testing.T) {
		testRebuildJSTSClosureLargeBarrel(t, graph.KindFunction)
	})
	t.Run("const", func(t *testing.T) {
		testRebuildJSTSClosureLargeBarrel(t, graph.KindVariable) // TS emits `export const` as a variable.
	})
}

func testRebuildJSTSClosureLargeBarrel(t *testing.T, kind graph.NodeKind) {
	t.Helper()
	ctx, build, opts := frontierFixture(t, 0)
	const src, dst = "use.ts", "target.ts"
	module := []string{"module"}
	for i := range 9000 {
		name := fmt.Sprintf("f%d", i)
		module = append(module, name, "", name, "1")
	}
	leaf := &graph.Node{ID: dst + "::f1", FilePath: dst, Name: "f1", Language: "typescript", Kind: kind, StartLine: 1}
	build.AddBatch([]*graph.Node{
		{ID: src, FilePath: src, Language: "typescript", Kind: graph.KindFile, Meta: map[string]any{graph.RebuildJSTSModuleMeta: []string{"module", "\x00import", "./target", "*", "0"}}},
		{ID: dst, FilePath: dst, Language: "typescript", Kind: graph.KindFile, Meta: map[string]any{graph.RebuildJSTSModuleMeta: module}},
		leaf,
	}, []*graph.Edge{
		{From: src, To: "unresolved::f1", Kind: graph.EdgeCalls, FilePath: src, Line: 2, Meta: map[string]any{graph.RebuildJSTSCallMeta: []string{"import", "./target", "f1", ""}}},
		{From: dst, To: leaf.ID, Kind: graph.EdgeDefines, FilePath: dst, Line: 1},
	})
	require.NoError(t, runRebuildMain(ctx, build, opts, false, RebuildMainInputs{}))
	got := rebuildFnPointerSaved(t, build)
	require.Len(t, got, 2)
	for _, edge := range got {
		if edge.Kind == graph.EdgeCalls {
			require.Equal(t, leaf.ID, edge.To)
		}
	}
}

func TestRebuildJSTSClosureHeldHop(t *testing.T) {
	ctx, build, opts := frontierFixture(t, 0)
	file := func(id string, facts []string) *graph.Node {
		return &graph.Node{ID: id, FilePath: id, Language: "typescript", Kind: graph.KindFile, Meta: map[string]any{graph.RebuildJSTSModuleMeta: facts}}
	}
	leaf := &graph.Node{ID: "live.ts::F", FilePath: "live.ts", Name: "F", Language: "typescript", Kind: graph.KindFunction, StartLine: 1}
	call := &graph.Edge{From: "app/use.ts", To: "unresolved::F", Kind: graph.EdgeCalls, FilePath: "app/use.ts", Line: 2, Meta: map[string]any{graph.RebuildJSTSCallMeta: []string{"import", "../index", "F", ""}}}
	build.AddBatch([]*graph.Node{file("app/use.ts", []string{"module"}), file("index.ts", []string{"module", "*", "./held.vue", "*", "0", "*", "./live", "*", "0"}), file("live.ts", []string{"module", "F", "", "F", "1"}), leaf}, []*graph.Edge{
		call,
		{From: "live.ts", To: leaf.ID, Kind: graph.EdgeDefines, FilePath: "live.ts", Line: 1},
	})
	var observed []string
	err := runRebuildMain(ctx, build, opts, false, RebuildMainInputs{
		HeldImportPoint: func(id string, isFile bool) (string, error) {
			if id == "held.vue" && isFile {
				return "vue", nil
			}
			return "", nil
		},
		MarkImportIsolation: func(caller, event, target, deferred, cause string) error {
			require.NotEmpty(t, event)
			observed = append(observed, caller+"/"+target+"/"+deferred+"/"+cause)
			return nil
		},
	})
	require.NoError(t, err)
	got := rebuildFnPointerSaved(t, build)
	require.Len(t, got, 2)
	require.Equal(t, leaf.ID, got[0].To)
	require.Equal(t, []string{"app/use.ts/live.ts/vue/held-endpoint"}, observed)
}

func TestRebuildJSTSExportRequiresDefines(t *testing.T) {
	ctx, build, opts := frontierFixture(t, 0)
	const src, dst = "use.ts", "target.ts"
	leaf := &graph.Node{ID: dst + "::F", FilePath: dst, Name: "F", Language: "typescript", Kind: graph.KindFunction, StartLine: 1}
	build.AddBatch([]*graph.Node{
		{ID: src, FilePath: src, Language: "typescript", Kind: graph.KindFile, Meta: map[string]any{graph.RebuildJSTSModuleMeta: []string{"module"}}},
		{ID: dst, FilePath: dst, Language: "typescript", Kind: graph.KindFile, Meta: map[string]any{graph.RebuildJSTSModuleMeta: []string{"module", "F", "", "F", "1"}}},
		leaf,
	}, []*graph.Edge{
		{From: src, To: "unresolved::F", Kind: graph.EdgeCalls, FilePath: src, Line: 2, Meta: map[string]any{graph.RebuildJSTSCallMeta: []string{"import", "./target", "F", ""}}},
		{From: src, To: leaf.ID, Kind: graph.EdgeDefines, FilePath: src, Line: 1}, // not the target file
	})
	require.NoError(t, runRebuildMain(ctx, build, opts, false, RebuildMainInputs{}))
	got := rebuildFnPointerSaved(t, build)
	require.Len(t, got, 2)
	require.Equal(t, "unresolved::F", got[0].To)
}

func TestRebuildJSTSExportRequiresDeclarationLine(t *testing.T) {
	for _, tc := range []struct {
		name, captured string
		defines, start int
	}{
		{"staleDefines", "1", 1, 2},   // An edge from a different declaration sharing the ID.
		{"unprovedExport", "0", 0, 0}, // Zero is not a source line.
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 0)
			const src, dst = "use.ts", "target.ts"
			leaf := &graph.Node{ID: dst + "::F", FilePath: dst, Name: "F", Language: "typescript", Kind: graph.KindFunction, StartLine: tc.start}
			build.AddBatch([]*graph.Node{
				{ID: src, FilePath: src, Language: "typescript", Kind: graph.KindFile, Meta: map[string]any{graph.RebuildJSTSModuleMeta: []string{"module"}}},
				{ID: dst, FilePath: dst, Language: "typescript", Kind: graph.KindFile, Meta: map[string]any{graph.RebuildJSTSModuleMeta: []string{"module", "F", "", "F", tc.captured}}},
				leaf,
			}, []*graph.Edge{
				{From: src, To: "unresolved::F", Kind: graph.EdgeCalls, FilePath: src, Line: 2, Meta: map[string]any{graph.RebuildJSTSCallMeta: []string{"import", "./target", "F", ""}}},
				{From: dst, To: leaf.ID, Kind: graph.EdgeDefines, FilePath: dst, Line: tc.defines},
			})
			require.NoError(t, runRebuildMain(ctx, build, opts, false, RebuildMainInputs{}))
			got := rebuildFnPointerSaved(t, build)
			require.Len(t, got, 2)
			for _, e := range got {
				if e.Kind == graph.EdgeCalls {
					require.Equal(t, "unresolved::F", e.To)
				}
			}
		})
	}
}

func TestRebuildJSTSValueCacheOrder(t *testing.T) {
	// The same module and original export yield different answers when
	// resolving an unaliased value call and a renamed value call.
	for _, alias := range []string{"a", "y"} {
		t.Run(alias, func(t *testing.T) {
			for _, mode := range []string{"alias-alone", "original-alone", "together", "reverse", "two-pages"} {
				t.Run(mode, func(t *testing.T) {
					ctx, build, opts := frontierFixture(t, 0)
					const file = "app/use.ts"
					prefix := "import { x, x as " + alias + " } from '../lib/a'; import { other } from '../lib/c';\n"
					sources := []struct{ path, src string }{
						{file, prefix},
						{"lib/a.ts", "type Call = () => number; const impl = () => 1; export const x = impl as Call;"},
						{"lib/c.ts", "type Call = () => number; const impl = () => 2; export const x = impl as Call; export const other = 1;"},
					}
					if mode != "original-alone" {
						sources[0].src += alias + "();"
					}
					sources[0].src += "\n"
					if mode != "alias-alone" {
						sources[0].src += "x();"
					}
					if mode == "reverse" {
						slices.Reverse(sources)
					}
					for _, in := range sources {
						r, err := parser.Extract(languages.NewTypeScriptExtractor(), in.path, []byte(in.src), parser.ExtractionOptions{CaptureJSTSImportFacts: true})
						require.NoError(t, err)
						build.AddBatch(r.Nodes, r.Edges)
						r.ReleaseTree()
					}
					if mode == "two-pages" {
						// Pending key order is From, Kind, To, File, Line.
						// Keep x and the alias on distinct original pages.
						fill := "b"
						if alias == "y" {
							fill = "xa"
						}
						for line := 1; line <= resolvePendingPageRows; line++ {
							build.AddEdge(&graph.Edge{From: file, To: "unresolved::" + fill, Kind: graph.EdgeCalls, FilePath: file, Line: 100 + line})
						}
					}
					wanted := map[int]string{}
					if mode != "original-alone" {
						wanted[2] = "lib/a.ts::x"
					}
					if mode != "alias-alone" {
						wanted[3] = "unresolved::x"
					}
					require.NoError(t, runRebuildMain(ctx, build, opts, false, RebuildMainInputs{}))
					seen := make(map[int]string)
					require.NoError(t, build.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
						if e.FilePath != file || e.Kind != graph.EdgeCalls || e.Line >= 100 {
							return nil
						}
						_, duplicate := seen[e.Line]
						require.False(t, duplicate)
						seen[e.Line] = e.To
						if e.Line == 2 {
							require.Equal(t, graph.OriginASTResolved, e.Origin)
							require.Equal(t, 0.9, e.Confidence)
							require.Equal(t, "import_closure", e.Meta["resolution"])
						}
						return nil
					}))
					require.Equal(t, wanted, seen)
				})
			}
		})
	}
}

func TestRebuildJSTSCallAliasModulePoint(t *testing.T) {
	const caller, file, module = "app/use.ts", "lib/f.ts", "@lib/exact"
	readErr := errors.New("unreadable alias proof")
	for _, tc := range []struct {
		name, answer, filepath, repo, want string
		kind                               graph.NodeKind
		native, install                    bool
		proofErr                           error
	}{
		{"exact", file, file, "repo", file, graph.KindFile, true, true, nil},
		{"nonAliasDecoy", file, file, "repo", "", graph.KindFile, false, true, nil},
		{"missingNode", "lib/missing.ts", "lib/missing.ts", "repo", "", graph.KindFile, true, false, nil},
		{"wrongKind", file, file, "repo", "", graph.KindVariable, true, true, nil},
		{"wrongFilePath", file, "lib/other.ts", "repo", "", graph.KindFile, true, true, nil},
		{"nonJSTS", "lib/f.go", "lib/f.go", "repo", "", graph.KindFile, true, true, nil},
		{"foreignRepo", file, file, "foreign", "", graph.KindFile, true, true, nil},
		{"callbackError", "", "", "", "", graph.KindFile, true, false, readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, build, _ := frontierFixture(t, 0)
			nodes := []*graph.Node{{ID: caller, FilePath: caller, Kind: graph.KindFile, Language: "typescript", RepoPrefix: "repo"},
				{ID: file + "::F", FilePath: file, Name: "F", Kind: graph.KindFunction, RepoPrefix: "repo"}}
			if tc.install {
				nodes = append(nodes, &graph.Node{ID: tc.answer, FilePath: tc.filepath, Kind: tc.kind, RepoPrefix: tc.repo})
			}
			build.AddBatch(nodes, nil)
			called := false
			c := rebuildJSTSClosure{edge: &graph.Edge{FilePath: caller}, frontier: &rebuildLinkFrontier{
				view: build.RebuildView(),
				imports: rebuildMainImportInputs{
					jsts: rebuildJSTSImportInputs{rewriteNpm: func(string, string) (string, string, error) { return "", "", nil }, pathAlias: func(string, string) (string, string, error) {
						if tc.native {
							return "lib/f", "", nil
						}
						return "", "", nil
					}},
					jstsCallAlias: func(string, string) (string, error) {
						called = true
						return tc.answer, tc.proofErr
					},
				},
			}}
			got, err := c.modulePoint(ctx, caller, module, "F")
			require.ErrorIs(t, err, tc.proofErr)
			require.Equal(t, tc.native, called)
			require.Equal(t, tc.want, got)
		})
	}
}
