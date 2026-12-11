package indexer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

func TestRebuildJSTSCheckoutCoScope(t *testing.T) {
	snapshot := rebuildJSTSCheckoutSnapshot(t, false, map[string]string{
		"app/use.ts":    "import { F } from '@lib/exact';\nexport function Caller(): number { return F(); }\n",
		"lib/real.ts":   "export function F() { return 123; }",
		"lib/decoy.ts":  "export function F() { return 'wrong'; }",
		"other.js":      "export {};",
		"tsconfig.json": `{"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","paths":{"@lib/exact":["./lib/real.ts"]}},"files":["app/use.ts"]}`,
		"jsconfig.json": `{"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","paths":{"@lib/exact":["./lib/decoy.ts"]}},"files":["other.js"]}`,
	})
	require.Contains(t, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts"), graph.EdgeImports), "lib/decoy.ts::F")
	require.Equal(t, []string{"unresolved::F"}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts::Caller"), graph.EdgeCalls))
}

func TestRebuildJSTSCheckoutRelativeMiss(t *testing.T) {
	for _, tc := range []struct {
		name          string
		externalCalls bool
	}{
		{"synthesisOff", false},
		{"synthesisOn", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := rebuildJSTSCheckoutSnapshot(t, tc.externalCalls, map[string]string{
				"app/use.ts":        "import * as ns from '../lib/u';\nexport function Caller() { return ns.F(); }\n",
				"lib/u.ts":          "export * from 'outside';",
				"decoys/u/rogue.ts": "export function F() {}",
			})
			require.Equal(t, []string{"unresolved::extern::../lib/u::F"}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts::Caller"), graph.EdgeCalls))
		})
	}
}

func TestRebuildJSTSCheckoutRelativeRootMiss(t *testing.T) {
	for _, tc := range []struct {
		name  string
		decoy bool
	}{
		{"withDecoy", true},
		{"withoutDecoy", false},
	} {
		for _, synth := range []bool{false, true} {
			t.Run(tc.name+"/synthesis="+strconv.FormatBool(synth), func(t *testing.T) {
				files := map[string]string{
					"app/use.ts": "import * as ns from '../lib/u';\nexport function Caller() { return ns.F(); }\n",
				}
				if tc.decoy {
					files["decoys/u/rogue.ts"] = "export function F() {}"
				}
				snapshot := rebuildJSTSCheckoutSnapshot(t, synth, files)
				require.Equal(t, []string{"unresolved::extern::../lib/u::F"}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts::Caller"), graph.EdgeCalls))
			})
		}
	}
}

func TestRebuildJSTSCheckoutBuiltinReceiverScope(t *testing.T) {
	const caller = "import * as fs from 'fs';\nexport function Caller() { return fs.readFile(); }\n"
	for _, tc := range []struct {
		name, want string
		files      map[string]string
	}{
		{"baseURLBuiltin", "unresolved::extern::fs::readFile", map[string]string{
			"app/use.ts":    caller,
			"lib/fs.ts":     "export function readFile() { return 123; }",
			"tsconfig.json": `{"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","baseUrl":"./lib","ignoreDeprecations":"6.0","noEmit":true,"types":[]},"files":["app/use.ts"]}`,
		}},
		{"rootAliasBuiltin", "unresolved::extern::fs::readFile", map[string]string{
			"app/use.ts":    caller,
			"lib/fs.ts":     "export function readFile() { return 123; }",
			"tsconfig.json": `{"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","paths":{"fs":["./lib/fs.ts"]}},"files":["app/use.ts"]}`,
		}},
		{"coScopeBuiltin", "unresolved::extern::fs::readFile", map[string]string{
			"app/use.ts":    caller,
			"lib/fs.ts":     "export function readFile() { return 123; }",
			"tsconfig.json": `{"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","paths":{"fs":["./lib/fs.ts"]},"noEmit":true,"types":[]},"files":["app/use.ts"]}`,
			"jsconfig.json": `{"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","paths":{"@other":["./other.js"]}},"files":["other.js"]}`,
			"other.js":      "export {};",
		}},
		{"builtinWithoutLiveEndpoint", "unresolved::extern::fs::readFile", map[string]string{
			"app/use.ts": caller,
			"fs.d.ts":    "declare module 'fs' { export function readFile(): void; }",
		}},
	} {
		for _, synth := range []bool{false, true} {
			t.Run(tc.name+"/synthesis="+strconv.FormatBool(synth), func(t *testing.T) {
				snapshot := rebuildJSTSCheckoutSnapshot(t, synth, tc.files)
				require.Equal(t, []string{tc.want}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts::Caller"), graph.EdgeCalls))
			})
		}
	}
}

func TestRebuildJSTSCheckoutWildcardAlias(t *testing.T) {
	const config = `{"compilerOptions":{"module":"Node16","moduleResolution":"Node16","paths":{"*":["./*"],"@x/*":["./src/*"]},"noEmit":true,"types":[]}}`
	for _, synth := range []bool{false, true} {
		t.Run("synthesis="+strconv.FormatBool(synth), func(t *testing.T) {
			for _, tc := range []struct{ specifier, member string }{
				{"node:fs", "readFile"},
				{"node:path", "join"},
				{"bun:test", "test"},
				{"@scope/pkg:sub", "F"},
				{"a/b:sub", "F"},
			} {
				t.Run(tc.specifier, func(t *testing.T) {
					snapshot := rebuildJSTSCheckoutSnapshot(t, synth, map[string]string{
						"app/use.ts":    "import * as ns from '" + tc.specifier + "';\nexport function Caller() { return ns." + tc.member + "(); }\n",
						"tsconfig.json": config,
					})
					require.Equal(t, []string{"unresolved::extern::" + tc.specifier + "::" + tc.member}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts::Caller"), graph.EdgeCalls))
					require.Equal(t, []string{"external::" + tc.specifier}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts"), graph.EdgeImports))
				})
			}
			t.Run("exactColonAlias", func(t *testing.T) {
				snapshot := rebuildJSTSCheckoutSnapshot(t, synth, map[string]string{
					"app/use.ts":    "import * as ns from '@scope/pkg:sub';\nexport function Caller() { return ns.F(); }\n",
					"tsconfig.json": `{"compilerOptions":{"module":"Node16","moduleResolution":"Node16","paths":{"*":["./*"],"@scope/pkg:sub":["./src/real.ts"]},"noEmit":true,"types":[]}}`,
					"src/real.ts":   "export function F() { return 123; }",
				})
				require.Equal(t, []string{"src/real.ts"}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts"), graph.EdgeImports))
				require.Equal(t, []string{"unresolved::extern::@scope/pkg:sub::F"}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts::Caller"), graph.EdgeCalls))
			})
			t.Run("fileAlias", func(t *testing.T) {
				snapshot := rebuildJSTSCheckoutSnapshot(t, synth, map[string]string{
					"app/use.ts":    "import { F } from '@x/real';\nexport function Caller() { return F(); }\n",
					"tsconfig.json": config,
					"src/real.ts":   "export function F() { return 123; }",
				})
				require.Equal(t, []string{"src/real.ts::F", "src/real.ts"}, rebuildJSTSCheckoutTargets(snapshot.GetOutEdges("app/use.ts"), graph.EdgeImports))
			})
		})
	}
}

// The first two target IDs are the declarations selected by TypeScript:
// @lib/exact -> lib/f.ts; @lib/f -> lib/barrel/f.ts -> lib/f.ts::F.
func TestRebuildJSTSCheckoutCallAlias(t *testing.T) {
	const target = "lib/f.ts::F"
	const pending = "unresolved::F"
	const exact = `"@lib/exact":["./lib/f.ts"]`
	const wildcard = `"@lib/*":["./lib/barrel/*"]`
	for _, tc := range []struct {
		name, spec, paths, extraConfig, want, wantImport string
		files                                            map[string]string
	}{
		{"exact", "@lib/exact", exact, "", target, target, nil},
		{"wildcard", "@lib/f", wildcard, "", target, "lib/barrel/f.ts", map[string]string{"lib/barrel/f.ts": "export { F } from '../f.ts';"}},
		{"emptyWildcardPackageFallback", "pkg", `"pkg*":["./lib/f*.ts"]`, "", pending, target, map[string]string{
			"node_modules/pkg/package.json": `{"exports":"./other.ts"}`,
			"node_modules/pkg/other.ts":     "export function F() { return 2; }",
		}},
		{"caseFoldedRival", "@lib/exact", `"@lib/exact":["./lib/g"]`, "", pending, "lib/g.js::F", map[string]string{
			"lib/g.js": "export function F() { return 1; }",
			"lib/G.ts": "export function F() { return 2; }",
		}},
		{"barrelMissingExplicitTS", "@lib/exact", `"@lib/exact":["./lib/barrel.ts"]`, "", pending, "lib/barrel.ts", map[string]string{
			"lib/barrel.ts": "export { F } from './g.ts';",
			"lib/g.tsx":     "export function F() { return 2; }",
		}},
		{"barrelDeclarationRival", "@lib/exact", `"@lib/exact":["./lib/barrel.ts"]`, "", pending, "lib/barrel.ts", map[string]string{
			"lib/barrel.ts": "export { F } from './g.ts';",
			"lib/g.ts":      "export function F() { return 1; }",
			"lib/g.d.ts":    "export declare function F(): number;",
		}},
		{"barrelPackageEntry", "@lib/exact", `"@lib/exact":["./lib/barrel.ts"]`, "", pending, "lib/barrel.ts", map[string]string{
			"lib/barrel.ts":      "export { F } from './g';",
			"lib/g/package.json": `{"types":"./actual.ts"}`,
			"lib/g/index.ts":     "export function F() { return 1; }",
			"lib/g/actual.ts":    "export function F() { return 2; }",
		}},
		{"competingStem", "@lib/exact", exact, "", pending, target, map[string]string{"lib/f.tsx": "export function F() { return 2; }"}},
		{"twoTargets", "@lib/exact", `"@lib/exact":["./lib/f.ts","./lib/other.ts"]`, "", pending, target, nil},
		{"discardedTarget", "@lib/exact", `"@lib/exact":["./lib/f.ts","./lib/*"]`, "", pending, target, nil},
		{"secondConfig", "@lib/exact", exact, "", pending, target, map[string]string{"app/tsconfig.json": `{}`}},
		{"caseFoldedConfig", "@lib/exact", exact, "", pending, target, map[string]string{
			"app/TSCONFIG.json": `{"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","paths":{"@lib/exact":["../alternate.ts"]},"noEmit":true,"types":[]},"files":["use.ts"]}`,
			"alternate.ts":      "export function F() { return 2; }",
		}},
		{"extends", "@lib/exact", exact, `"extends":"./base.json",`, pending, target, map[string]string{"base.json": `{}`}},
		{"multiWildcard", "@lib/a/tail*", `"@lib/*/tail*":["./lib/*.ts"]`, "", pending, "lib/a.ts::F", map[string]string{"lib/a.ts": "export function F() {}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "caseFoldedRival" || tc.name == "caseFoldedConfig" {
				root := t.TempDir()
				writeRebuildTSAliasFixtureFile(t, root, "G.ts", "")
				if _, err := os.Stat(filepath.Join(root, "g.ts")); errors.Is(err, os.ErrNotExist) {
					t.Skip("fixture requires a case-insensitive filesystem")
				} else {
					require.NoError(t, err)
				}
			}
			files := map[string]string{
				"app/use.ts":    fmt.Sprintf("import { F } from %q;\nexport function Caller() { return F(); }", tc.spec),
				"lib/f.ts":      "export function F() { return 1; }",
				"tsconfig.json": `{` + tc.extraConfig + `"compilerOptions":{"module":"ESNext","moduleResolution":"Bundler","paths":{` + tc.paths + `},"noEmit":true,"allowImportingTsExtensions":true,"types":[]},"files":["app/use.ts"]}`,
			}
			maps.Copy(files, tc.files)
			rebuildJSTSCheckoutCuts(t, false, files, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
				assert.Equal(t, []string{tc.want}, rebuildJSTSCheckoutTargets(s.GetOutEdges("app/use.ts::Caller"), graph.EdgeCalls), "%v call target", stage)
				assert.Contains(t, rebuildJSTSCheckoutTargets(s.GetOutEdges("app/use.ts"), graph.EdgeImports), tc.wantImport, "%v Native import", stage)
			})
		})
	}
}

func TestRebuildJSTSCheckoutPromiseSpawns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip(errRebuildBuildUnsupported.Error())
	}
	// Given real Promise calls in each TS function-owner shape.
	const file = "packages/agent/src/agent-loop.ts"
	root, src := rebuildInputFixture(t)
	writeRebuildTSAliasFixtureFile(t, root, file, `export function raceWithAbort(operation) {
    return Promise.reject(operation);
}
export function maybePromiseWithAbort(operation) {
    Promise.all([operation]);
    Promise.race([operation]);
    Promise.allSettled([operation]);
    Promise.reject(operation);
    return raceWithAbort(Promise.resolve(operation));
}
export class Agent {
    async run(operation) {
        Promise.resolve(operation);
        await Promise.all([operation]);
        Promise.race([operation]);
        Promise.allSettled([operation]);
        Promise.reject(operation);
    }
}
export const runArrow = (operation) => {
    Promise.resolve(operation);
    Promise.all([operation]);
    Promise.race([operation]);
    Promise.allSettled([operation]);
    Promise.reject(operation);
};`)
	writeRebuildTSAliasFixtureFile(t, root, "held.json", `{"held":true}`)
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "false")
	native := builderOpenStore(t, "native")
	builderIndex(t, native, root)
	rows := func(r graph.Reader, prefix string) []string {
		var edges []*graph.Edge
		for _, owner := range []string{"raceWithAbort", "maybePromiseWithAbort", "Agent.run", "runArrow"} {
			from := file + "::" + owner
			require.NotNil(t, r.GetNode(prefix+from))
			var promiseTargets, asyncTargets []string
			outgoing := r.GetOutEdges(prefix + from)
			for _, e := range outgoing {
				if e.Kind != graph.EdgeSpawns {
					continue
				}
				require.Equal(t, graph.OriginASTInferred, e.Origin)
				switch e.Meta["mode"] {
				case "promise":
					promiseTargets = append(promiseTargets, e.To)
					// The independent member Call at this same site keeps its
					// platform target; the Spawn must not inherit that target.
					member := strings.TrimPrefix(e.To, "unresolved::Promise.")
					entry := graph.PlatformBuiltin{Language: "ts", Category: "promise.static", Name: member}
					var calls []*graph.Edge
					for _, call := range outgoing {
						if call.Kind == graph.EdgeCalls && call.Line == e.Line && call.To == entry.ID(strings.TrimSuffix(prefix, "/")) {
							calls = append(calls, call)
						}
					}
					require.Len(t, calls, 1, "%s:%d independent Call for %s", from, e.Line, e.To)
					if prefix == "" {
						status, ok := calls[0].LinkStatus()
						require.True(t, ok)
						require.Equal(t, graph.LinkStatusProbablePlatform, status)
					}
				case "async":
					asyncTargets = append(asyncTargets, e.To)
				default:
					t.Fatalf("unexpected spawn: %+v", e)
				}
				row := *e
				row.From = strings.TrimPrefix(row.From, prefix)
				row.FilePath = strings.TrimPrefix(row.FilePath, prefix)
				edges = append(edges, &row)
			}
			wantTargets := []string{"unresolved::Promise.resolve", "unresolved::Promise.all", "unresolved::Promise.race", "unresolved::Promise.allSettled", "unresolved::Promise.reject"}
			if owner == "raceWithAbort" {
				wantTargets = []string{"unresolved::Promise.reject"}
			}
			require.ElementsMatch(t, wantTargets, promiseTargets, owner)
			if owner == "Agent.run" {
				require.Equal(t, []string{"unresolved::all"}, asyncTargets)
			} else {
				require.Empty(t, asyncTargets)
			}
		}
		return builderRenderEdges(edges)
	}
	want := rows(native, builderRepoPrefix+"/")
	// When Full rebuilds the same checkout, then both published cuts retain
	// every unresolved Spawn with its Native payload, including the await.
	// The separate member Calls keep their targets and rebuild platform status.
	rebuildJSTSCheckoutCutsAt(t, src, t.TempDir(), false, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
		require.Equal(t, want, rows(s, ""), "%v", stage)
	})
}

func TestRebuildJSTSCheckoutBuiltinTestEdges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip(errRebuildBuildUnsupported.Error())
	}
	root, src := rebuildInputFixture(t)
	const copilot = "packages/ai/test/github-copilot-oauth.test.ts"
	const mcp = "packages/ai/test/mcp-oauth.test.ts"
	writeRebuildTSAliasFixtureFile(t, root, copilot, `function jsonResponse(body: unknown, status: number = 200): Response {
	return new Response(JSON.stringify(body), { status });
}
function arrayPush() {
	const arr = [1, 2];
	return arr.push(3);
}`)
	writeRebuildTSAliasFixtureFile(t, root, mcp, `function jsonResponse(body: unknown, status = 200, headers?: Record<string, string>): Response {
	return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } });
}`)
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "false")
	native := builderOpenStore(t, "native")
	builderIndex(t, native, root)
	want := []*graph.Edge{
		{From: copilot + "::jsonResponse", To: "builtin::ts::json::stringify", Kind: graph.EdgeTests, FilePath: copilot, Line: 2, Origin: graph.OriginASTInferred},
		{From: copilot + "::arrayPush", To: "builtin::ts::array::push", Kind: graph.EdgeTests, FilePath: copilot, Line: 6, Origin: graph.OriginASTInferred},
		{From: mcp + "::jsonResponse", To: "builtin::ts::json::stringify", Kind: graph.EdgeTests, FilePath: mcp, Line: 2, Origin: graph.OriginASTInferred},
	}
	require.Equal(t, builderRenderEdges(want), rebuildCheckoutTestRows(t, native, builderRepoPrefix), "Native Tests rows")
	rebuildJSTSCheckoutCutsAt(t, src, t.TempDir(), false, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
		require.Equal(t, builderRenderEdges(want), rebuildCheckoutTestRows(t, s, ""), "%v Tests rows", stage)
		for _, e := range want {
			require.Nil(t, s.GetNode(e.To))
			var calls []*graph.Edge
			for _, call := range s.GetOutEdges(e.From) {
				if call.Kind == graph.EdgeCalls && call.To == e.To && call.FilePath == e.FilePath && call.Line == e.Line {
					calls = append(calls, call)
				}
			}
			require.Len(t, calls, 1)
			status, ok := calls[0].LinkStatus()
			require.True(t, ok)
			require.Equal(t, graph.LinkStatusProbablePlatform, status)
		}
	})
}

func TestRebuildGoCheckoutBuiltinTestEdges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip(errRebuildBuildUnsupported.Error())
	}
	const file = "subject_test.go"
	root, src := rebuildInputFixture(t)
	writeRebuildTSAliasFixtureFile(t, root, file, "package p\nfunc count(xs []int) int { return len(xs) }\n")
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "false")
	native := builderOpenStore(t, "native")
	builderIndex(t, native, root)
	want := &graph.Edge{From: file + "::count", To: "builtin::go::len", Kind: graph.EdgeTests, FilePath: file, Line: 2, Origin: graph.OriginASTInferred}
	require.Equal(t, builderRenderEdges([]*graph.Edge{want}), rebuildCheckoutTestRows(t, native, builderRepoPrefix), "Native Tests rows")
	rebuildJSTSCheckoutCutsAt(t, src, t.TempDir(), false, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
		require.Equal(t, builderRenderEdges([]*graph.Edge{want}), rebuildCheckoutTestRows(t, s, ""), "%v Tests rows", stage)
	})
}

func rebuildCheckoutTestRows(t *testing.T, r graph.Reader, repo string) []string {
	t.Helper()
	var got []*graph.Edge
	var prefix, stubPrefix string
	if repo != "" {
		prefix, stubPrefix = repo+"/", repo+"::"
	}
	for _, edge := range r.AllEdges() {
		if edge.Kind != graph.EdgeTests {
			continue
		}
		require.NotContains(t, edge.Meta, graph.MetaLinkStatus)
		row := *edge
		row.From = strings.TrimPrefix(row.From, prefix)
		row.To = strings.TrimPrefix(row.To, stubPrefix)
		row.FilePath = strings.TrimPrefix(row.FilePath, prefix)
		got = append(got, &row)
	}
	return builderRenderEdges(got)
}

func rebuildJSTSCheckoutTargets(edges []*graph.Edge, kind graph.EdgeKind) []string {
	var targets []string
	for _, edge := range edges {
		if edge.Kind == kind {
			targets = append(targets, edge.To)
		}
	}
	return targets
}

func rebuildJSTSCheckoutSnapshot(t *testing.T, externalCalls bool, files map[string]string) *store_pebble.Snapshot {
	t.Helper()
	return rebuildJSTSCheckoutCuts(t, externalCalls, files, nil)
}

func rebuildJSTSCheckoutCuts(t *testing.T, externalCalls bool, files map[string]string, check func(*store_pebble.Snapshot, store_pebble.Stage)) *store_pebble.Snapshot {
	t.Helper()
	root, src := rebuildInputFixture(t)
	for file, data := range files {
		writeRebuildTSAliasFixtureFile(t, root, file, data)
	}
	return rebuildJSTSCheckoutCutsAt(t, src, t.TempDir(), externalCalls, check)
}

func rebuildJSTSCheckoutCutsAt(t *testing.T, src *source.FilesystemSource, parseDir string, externalCalls bool, check func(*store_pebble.Snapshot, store_pebble.Stage)) *store_pebble.Snapshot {
	t.Helper()
	root := src.FrozenRoot().Name()
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", strconv.FormatBool(externalCalls))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg := config.Default().Index
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	req := rebuildBuildRequest{
		Root: root, ParseDir: parseDir, ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"typescript": {1}, "javascript": {2}, "json": {3}, "go": {4}},
		Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	headDir := filepath.Join(t.TempDir(), "head")
	head, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
	require.NoError(t, err)
	t.Cleanup(func() {
		if head != nil {
			require.NoError(t, head.Close())
		}
	})
	exe, err := os.Executable()
	require.NoError(t, err)
	var stages []store_pebble.Stage
	err = idx.runRebuildCheckout(ctx, src, req, nil, false, exe, []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), headDir,
		func(ctx context.Context, offer store_pebble.StageTables) error {
			stages = append(stages, offer.Witness.Stage)
			_, err := head.PublishStage(ctx, offer)
			if err == nil && check != nil && offer.Witness.Stage == store_pebble.StageRelations {
				snapshot := head.OpenSnapshot()
				defer func() { require.NoError(t, snapshot.Close()) }()
				require.NoError(t, snapshot.RequireStage(store_pebble.StageRelations))
				check(snapshot, store_pebble.StageRelations)
			}
			return err
		})
	require.NoError(t, err, "published stages: %v", stages)
	require.Equal(t, []store_pebble.Stage{store_pebble.StageManifest, store_pebble.StageFileGraph, store_pebble.StageRelations, store_pebble.StageContracts, store_pebble.StageDerived, store_pebble.StageSearch}, stages)
	if check != nil {
		err := head.Close()
		head = nil
		require.NoError(t, err)
		head, err = store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
		require.NoError(t, err)
	}
	snapshot := head.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
	require.NoError(t, snapshot.RequireStage(store_pebble.StageSearch))
	if check != nil {
		check(snapshot, store_pebble.StageSearch)
	}
	return snapshot
}
