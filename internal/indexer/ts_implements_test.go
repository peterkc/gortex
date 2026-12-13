package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/tsfacts"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

func TestTSImplementsNativeRebuildParity(t *testing.T) {
	const target = `export interface Target { run(x: string): void }`
	const owner = `export class Owner { public run(y: string): void {} }`
	for _, tc := range []struct {
		name, owner, target, extra string
		keep                       bool
	}{
		{"complete", owner, target, "", true},
		{"multiMethod", `export class Owner { public run(y: string): void {} ready(ok: boolean): number { return 1 } }`, `export interface Target { ready(state: boolean): number; run(x: string): void }`, "", true},
		{"editorReturn", `export class Owner { getCursor(): {line:number,col:number} {return {line:0,col:0}} }`, `export interface Target { getCursor(): number }`, "", false},
		{"property", owner, `export interface Target { run: (x:string) => void }`, "", false},
		{"dataProperty", owner, `export interface Target { run: number }`, "", false},
		{"private", `export class Owner { private run(x: string): void {} }`, target, "", false},
		{"protected", `export class Owner { protected run(x: string): void {} }`, target, "", false},
		{"static", `export class Owner { static run(x: string): void {} }`, target, "", false},
		{"hashPrivate", `export class Owner { #run(x: string): void {} }`, target, "", false},
		{"getter", `export class Owner { get run(): number { return 1 } }`, `export interface Target { run(): number }`, "", false},
		{"setter", `export class Owner { set run(x: string) {} }`, target, "", false},
		{"baseOnly", `class Base { run(x: string): void {} } export class Owner extends Base {}`, target, "", false},
		{"nestedObject", `export class Owner { make() { return { run(x: string): void {} } } }`, target, "", false},
		{"extends", owner, `export interface Parent { dispose(): void } export interface Target extends Parent { run(x: string): void }`, "", false},
		{"arity", owner, `export interface Target { run(): void }`, "", false},
		{"parameter", owner, `export interface Target { run(x: number): void }`, "", false},
		{"parameterOrder", `export class Owner { run(x: string, y: number): void {} }`, `export interface Target { run(y: number, x: string): void }`, "", false},
		{"optionalParameter", `export class Owner { run(x?: string): void {} }`, target, "", false},
		{"defaultParameter", `export class Owner { run(x: string = ""): void {} }`, target, "", false},
		{"restParameter", `export class Owner { run(...x: string[]): void {} }`, target, "", false},
		{"untyped", `export class Owner { run(x): void {} }`, target, "", false},
		{"returnUnannotated", `export class Owner { run(x: string) {} }`, target, "", false},
		{"returnPrimitiveMismatch", `export class Owner { run(x: string): number { return 1 } }`, target, "", false},
		{"promiseReturn", owner, `export interface Target { run(x: string): Promise<void> }`, "", false},
		{"unionReturn", owner, `export interface Target { run(x: string): number | boolean }`, "", false},
		{"aliasType", owner, `type Label = string; export interface Target { run(x: Label): void }`, "", false},
		{"genericOwner", `export class Owner<T> { run(x: string): void {} }`, target, "", false},
		{"genericTarget", owner, `export interface Target<T> { run(x: string): void }`, "", false},
		{"genericMethod", `export class Owner { run<T>(x: string): void {} }`, target, "", false},
		{"overloadOwner", `export class Owner { run(x: number): void; run(x: string): void {} }`, target, "", false},
		{"overloadTarget", owner, `export interface Target { run(x: string): void; run(x: number): void }`, "", false},
		{"optionalMember", owner, `export interface Target { run?(x: string): void }`, "", false},
		{"indexSignature", owner, `export interface Target { [k: string]: string; run(x: string): void }`, "", false},
		{"callSignature", owner, `export interface Target { (): void; run(x: string): void }`, "", false},
		{"constructSignature", owner, `export interface Target { new(): Target; run(x: string): void }`, "", false},
		{"mergedTarget", owner, `export interface Target { dispose(): void } ` + target, "", false},
		{"duplicateID", `function make() { class Owner {} } ` + owner, target, "", false},
		{"sameNameClass", owner, target, `export class Owner { run(x: number): void {} }`, false},
		{"sameNameInterface", owner, target, `export interface Target { run(x: number): void }`, false},
		{"moduleAugmentation", owner, target, `import "./target"; declare module "./target" { interface Target { extra(): void } }`, false},
		{"globalAugmentation", owner, `interface Target { run(x: string): void }`, `export {}; declare global { interface Target { extra(): void } }`, false},
		{"unrelatedAugmentation", owner, target, `import "./target"; declare module "./target" { interface Unrelated { extra(): void } }`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]string{}
			if tc.extra != "" {
				extra["extra.ts"] = tc.extra
			}
			want := []string(nil)
			if tc.keep {
				want = []string{"owner.ts::Owner -> target.ts::Target"}
			}
			if tc.name == "baseOnly" {
				want = []string{"owner.ts::Base -> target.ts::Target"}
			}
			checkTSImplements(t, "owner.ts", tc.owner, "target.ts", tc.target, extra, want)
		})
	}
	for _, ext := range []string{".ts", ".tsx", ".mts", ".cts"} {
		t.Run(ext, func(t *testing.T) {
			path := "owner" + ext
			checkTSImplements(t, path, owner, "target.ts", target, nil, []string{path + "::Owner -> target.ts::Target"})
		})
	}
	t.Run("mixedJS", func(t *testing.T) {
		checkTSImplements(t, "owner.js", `export class Owner { run(x) {} }`, "target.ts", target, nil, nil)
	})
}

func checkTSImplements(t *testing.T, ownerPath, owner, targetPath, target string, extra map[string]string, want []string) {
	t.Helper()
	ctx := t.Context()
	reg := builderRegistry()
	sources := map[string]string{ownerPath: owner, targetPath: target}
	for path, raw := range extra {
		sources[path] = raw
	}
	var receipts []store_pebble.ParseFacts
	var nodes []*graph.Node
	var edges []*graph.Edge
	for path, source := range sources {
		extractor, ok := reg.GetByExtension(filepath.Ext(path))
		require.True(t, ok)
		result, err := extractor.Extract(path, []byte(source))
		require.NoError(t, err)
		require.Zero(t, result.ParseErrors, path)
		receipts = append(receipts, store_pebble.ParseFacts{
			File:              graph.FileMetaRow{FilePath: path, NodeCount: len(result.Nodes)},
			EffectiveLanguage: extractor.Language(), Nodes: result.Nodes, Edges: result.Edges,
		})
		nodes = append(nodes, result.Nodes...)
		edges = append(edges, result.Edges...)
	}
	var nativeSets [][]string
	for _, mode := range []string{"full", "scoped", "frontier-owner", "frontier-target"} {
		native := graph.New()
		native.AddBatch(nodes, edges)
		r := resolver.New(native)
		ownerID, targetID := ownerPath+"::Owner", targetPath+"::Target"
		switch mode {
		case "full":
			r.InferImplements()
		case "scoped":
			r.InferImplementsScoped(map[string]bool{ownerID: true}, map[string]bool{targetID: true})
		case "frontier-owner":
			r.InferImplementsForFrontier(map[string]bool{ownerID: true}, nil)
		case "frontier-target":
			r.InferImplementsForFrontier(map[string]bool{targetID: true}, nil)
		}
		var got []string
		for _, e := range native.AllEdges() {
			if e.Kind == graph.EdgeImplements {
				got = append(got, e.From+" -> "+e.To)
			}
		}
		if mode == "frontier-owner" {
			var incident []string
			for _, pair := range want {
				if strings.HasPrefix(pair, ownerID+" -> ") {
					incident = append(incident, pair)
				}
			}
			assert.ElementsMatch(t, incident, got, mode)
		} else {
			assert.ElementsMatch(t, want, got, mode)
			nativeSets = append(nativeSets, got)
		}
	}
	build, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "working"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, build.Close()) })
	build.AddBatch(nodes, edges)
	require.NoError(t, resolver.RunRebuildImplements(ctx, build, func(yield func(store_pebble.ParseFacts, error) bool) {
		for _, receipt := range receipts {
			if !yield(receipt, nil) {
				return
			}
		}
	}))
	var rebuilt []string
	require.NoError(t, build.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
		if e.Kind == graph.EdgeImplements {
			rebuilt = append(rebuilt, e.From+" -> "+e.To)
		}
		return nil
	}))
	assert.ElementsMatch(t, want, rebuilt, "rebuild")
	for _, native := range nativeSets {
		require.ElementsMatch(t, native, rebuilt)
	}
}

func TestTSImplementsRebuildCheckoutAfterReturnTypeEdit(t *testing.T) {
	const file, target = "owner.ts", "target.ts"
	const want = file + "::Input -> " + target + "::Target"
	root, src := rebuildInputFixture(t)
	cache := t.TempDir()
	writeRebuildTSAliasFixtureFile(t, root, target, `export interface Target { cursor(): number }
export interface Component { cursor(): string }`)
	for _, tc := range []struct {
		name, text string
		infer      bool
	}{
		{"number", `export class Input { cursor(): number { return 1 } }`, true},
		{"string", `export class Input { cursor(): string { return "1" } }`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeRebuildTSAliasFixtureFile(t, root, file, `import { Component } from "./target";
export class Editor implements Component { cursor(): string { return "1" } }
`+tc.text)
			rebuildJSTSCheckoutCutsAt(t, src, cache, false, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
				got := hierarchyImplements(s)
				require.NoError(t, s.ReadError())
				require.Contains(t, got, file+"::Editor -> "+target+"::Component", stage, "explicit edge")
				if tc.infer {
					require.Contains(t, got, want, stage)
				} else {
					require.NotContains(t, got, want, stage)
				}
				require.NotContains(t, got, file+"::Editor -> "+target+"::Target", stage)
			})
		})
	}
}

func TestTSImplementsNativeFrontierAfterReturnTypeEdit(t *testing.T) {
	for _, path := range []string{"owner.ts", "target.ts", "augment.ts"} {
		t.Run(path, func(t *testing.T) { checkTSImplementsFrontierEdit(t, path) })
	}
}

func checkTSImplementsFrontierEdit(t *testing.T, edited string) {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "ts-hierarchy-edit")
	const file, target, augment = "owner.ts", "target.ts", "augment.ts"
	sources := map[string]string{
		file:    `export class Input { cursor(): number { return 1 } }`,
		target:  `export interface Target { cursor(): number }`,
		augment: `export {};`,
	}
	builderWriteTree(t, dir, sources)
	store := builderOpenStore(t, "ts-hierarchy-edit")
	builderIndex(t, store, dir)
	before := hierarchyImplements(store)
	require.Len(t, before, 1)
	require.Contains(t, before[0], file+"::Input -> ")
	overrides := func(r graph.Reader) []graph.EdgeIdentity {
		var rows []graph.EdgeIdentity
		for e := range r.EdgesByKind(graph.EdgeOverrides) {
			rows = append(rows, graph.EdgeIdentityFor(e))
		}
		return rows
	}
	require.Empty(t, overrides(store))
	compareClean := func() {
		t.Helper()
		clean := builderOpenStore(t, "ts-hierarchy-edit-clean")
		builderIndex(t, clean, dir)
		require.Equal(t, hierarchyImplements(clean), hierarchyImplements(store))
		require.ElementsMatch(t, overrides(clean), overrides(store))
		require.Empty(t, overrides(store), "interface signatures do not produce method nodes")
	}
	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	idx.rootPath = dir
	path := filepath.Join(dir, edited)
	source := `export class Input { cursor(): string { return "1" } }`
	switch edited {
	case target:
		source = `export interface Target { cursor(): string }`
	case augment:
		source = `import "./target"; declare module "./target" { interface Target { extra(): void } }`
	}
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	require.NoError(t, idx.IndexFile(path))
	require.Empty(t, hierarchyImplements(store))
	compareClean()
	if edited == target {
		rebuildJSTSCheckoutCuts(t, false, map[string]string{
			file: `export class Input { cursor(): number { return 1 } }`, target: source,
		}, func(snapshot *store_pebble.Snapshot, stage store_pebble.Stage) {
			require.Empty(t, hierarchyImplements(snapshot), stage)
			require.NoError(t, snapshot.ReadError())
		})
	}
	if edited == target || edited == augment {
		require.NoError(t, os.WriteFile(path, []byte(sources[edited]), 0o644))
		require.NoError(t, idx.IndexFile(path))
		require.Equal(t, before, hierarchyImplements(store))
		compareClean()
	}
}

// This is the plan consumed by the hierarchy coordinator on a Go method edit.
// The new TypeScript dependency must not add any Go invalidation.
func TestTSImplementsGoEditInvalidationUnchanged(t *testing.T) {
	const file = "job.go"
	extractor, ok := builderRegistry().GetByExtension(".go")
	require.True(t, ok)
	parse := func(raw string) (derivedFingerprints, []*graph.Node) {
		result, err := extractor.Extract(file, []byte(raw))
		require.NoError(t, err)
		_, derived, ok := extractionFingerprints(result)
		require.True(t, ok)
		return derived, result.Nodes
	}
	before, old := parse(hierarchyFrontierBase)
	after, fresh := parse(hierarchyFrontierBase + "\nfunc (Idle) Run() int { return 3 }\n")
	plan := derivedPlanForDelta(before, after, true, file, old, fresh)
	require.Empty(t, plan.tsDeclarationNames)
	payload, err := json.Marshal(plan)
	require.NoError(t, err)
	require.JSONEq(t, `{"flags":1,"files":["job.go"],"type_ids":["job.go::Idle","job.go::Job","job.go::Runner"]}`, string(payload))
}

func TestTSImplementsRepoPassAfterEdit(t *testing.T) {
	const owner, target, duplicate = "owner.ts", "target.ts", "duplicate.ts"
	const pair = builderRepoPrefix + "/owner.ts::Input -> " + builderRepoPrefix + "/target.ts::Target"
	for _, tc := range []struct {
		name, path, source string
	}{
		{"index_again", target, `export interface Target { cursor(): string }`},
		{"resolve_all", target, `export interface Target { cursor(): string }`},
		{"global_full", target, `export interface Target { cursor(): string }`},
		{"global_scoped", target, `export interface Target { cursor(): string }`},
		{"duplicate_declaration", duplicate, `export interface Target { extra(): void }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builderIsolateGit(t)
			t.Setenv("GORTEX_MERKLE", "1")
			t.Setenv("GORTEX_INDEX_SCOPED_GLOBAL_PASSES", "1")
			dir := builderTempDir(t, "ts-implements")
			sources := map[string]string{
				owner:  `export class Input { cursor(): number { return 1 } }`,
				target: `export interface Target { cursor(): number }`,
			}
			builderWriteTree(t, dir, sources)
			store := builderOpenStore(t, "ts-implements")
			idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			idx.SetRepoPrefix(builderRepoPrefix)
			idx.SetWorkspaceID(builderRepoPrefix)
			idx.SetProjectID(builderRepoPrefix)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			require.Equal(t, []string{pair}, hierarchyImplements(store))
			require.FileExists(t, merkleTreeFile(dir))

			path := filepath.Join(dir, tc.path)
			prior, err := os.Stat(filepath.Join(dir, target))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, []byte(tc.source), 0o644))
			// Merkle reuses hashes for unchanged mtimes. Make this edit visible
			// even on filesystems with a coarse timestamp resolution.
			stamp := prior.ModTime().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(path, stamp, stamp))
			if tc.name == "index_again" {
				_, err := idx.Index(dir)
				require.NoError(t, err)
			} else {
				// Stage the Merkle diff without running the per-save frontier.
				// The old row must still be present when the repo pass starts.
				idx.SetDeferGlobalPasses(true)
				result, err := idx.IncrementalReindexPaths(dir, nil)
				require.NoError(t, err)
				require.Empty(t, result.FailedFiles)
				require.Equal(t, 1, result.StaleFileCount)
				require.Equal(t, []string{pair}, hierarchyImplements(store), "before the deferred pass")
				switch tc.name {
				case "global_full", "global_scoped":
					mi := &MultiIndexer{graph: store, logger: zap.NewNop()}
					mi.BeginBatch()
					if tc.name == "global_scoped" {
						mi.ArmBatchScope(map[string]struct{}{builderRepoPrefix: {}})
					}
					mi.EndBatchContext(t.Context())
				default:
					idx.ResolveAll()
				}
			}
			// Compare the whole implements set, not just the changed pair.
			clean := builderOpenStore(t, "ts-implements-clean")
			cleanDir := builderTempDir(t, "ts-implements-clean")
			sources[tc.path] = tc.source
			builderWriteTree(t, cleanDir, sources)
			builderIndex(t, clean, cleanDir)
			want := hierarchyImplements(clean)
			require.Empty(t, want)
			assert.Equal(t, want, hierarchyImplements(store), "after the repo pass")
			if tc.path == duplicate {
				require.NoError(t, os.Remove(path))
				result, err := idx.IncrementalReindexPaths(dir, nil)
				require.NoError(t, err)
				require.Equal(t, 1, result.DeletedFileCount)
				idx.ResolveAll()
				require.Equal(t, []string{pair}, hierarchyImplements(store), "after removing the duplicate")
			}
		})
	}
}

func TestTSImplementsModuleProofSurvivesSQLite(t *testing.T) {
	const file = "server.ts"
	const ownerID, ifaceID = file + "::Logger", file + "::Console"
	const iface = `interface Console { trace(msg: string): void }`
	const owner = `class Logger { trace(msg: string): void {} }`
	for _, tc := range []struct {
		name, prefix string
		want         []string
	}{
		{"script", "", nil},
		{"export", "export {};\n", []string{ownerID + " -> " + ifaceID}},
		{"import", "import './other';\n", []string{ownerID + " -> " + ifaceID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extractor, ok := builderRegistry().GetByExtension(".ts")
			require.True(t, ok)
			res, err := extractor.Extract(file, []byte(tc.prefix+iface+"\n"+owner))
			require.NoError(t, err)
			require.Zero(t, res.ParseErrors)
			store := builderOpenStore(t, "ts-module")
			require.NoError(t, store.AddBatchChecked(res.Nodes, res.Edges))
			r := resolver.New(store)
			assert.Equal(t, len(tc.want), r.InferImplements())
			assert.Equal(t, tc.want, hierarchyImplements(store))
			for _, id := range []string{ownerID, ifaceID} {
				n := store.GetNode(id)
				require.NotNil(t, n)
				if len(tc.want) == 0 {
					assert.NotContains(t, n.Meta, tsfacts.ImplementsMethods)
				} else {
					assert.Equal(t, map[string]any{"trace": "sv"}, n.Meta[tsfacts.ImplementsMethods])
				}
			}
		})
	}
}
