package indexer

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
)

func TestRebuildRelationImportObserverInputErrors(t *testing.T) {
	const caller = "main.ts"
	census := &rebuildExtractorCensus{admitted: 1, byPath: map[string]string{caller: "typescript"}, originByGraphPath: map[string]string{caller: caller}}
	const spec = "pkg"
	for _, tc := range []struct {
		name, want string
		setup      func(*testing.T) (string, rebuildDigest)
		cause      error
	}{
		{"missing sidecar", rebuildInputSidecarName, func(t *testing.T) (string, rebuildDigest) {
			return t.TempDir(), rebuildDigest{1}
		}, fs.ErrNotExist},
		{"corrupt sidecar", "sidecar format", func(t *testing.T) (string, rebuildDigest) {
			lease := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(lease, rebuildInputSidecarName), []byte("invalid\n"+rebuildInputSidecarMagic), 0o600))
			return lease, rebuildDigest{1}
		}, errRebuildInputSidecar},
		{"manifest disagrees with namespace", "npm manifest", func(t *testing.T) (string, rebuildDigest) {
			left := int64(rebuildCppRawLimit)
			return writeRebuildNpmCodecTestSidecar(t, []rebuildNamespaceRow{{".", rebuildNamespaceCloseExact}},
				rebuildNpmCodecTestRow(t, "package.json", `{}`, &left))
		}, errRebuildInputSidecar},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lease, digest := tc.setup(t)
			job := rebuildFileStages{workDir: lease, witness: store_pebble.Witness{FrozenInputs: store_pebble.HeadDigest(digest)}}
			observe := rebuildRelationImportObserver(t.Context(), job, census, []string{"vue"}, "")
			for range 2 {
				_, _, proved, err := observe(caller, spec)
				require.False(t, proved)
				require.ErrorIs(t, err, tc.cause)
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestRebuildRelationImportObserverAliasProof(t *testing.T) {
	const spec = "@pkg"
	config, err := tsalias.ParseFrozenAliasConfig([]byte(`{"compilerOptions":{"paths":{
		"@pkg":["held.ts","live.ts"],"@bad":["held.ts","../outside.ts"],
		"@pending":["held.ts","unknown/next.ts"],"@unproved":["unknown/next.ts"],
		"@nativebad":["../outside.ts","held.ts"],"@denied":["denied.ts"],"@invalid":["bad:probe.ts"]}}}`))
	require.NoError(t, err)
	row, err := rebuildTSAliasConfigSidecarRow(rebuildTSAliasFact{Kind: rebuildTSAliasConfig, Path: "jsconfig.json", Present: true, Digest: rebuildDigest{1}, Config: config})
	require.NoError(t, err)
	partial, err := rebuildTSAliasConfigSidecarRow(rebuildTSAliasFact{Kind: rebuildTSAliasConfig, Path: "partial/jsconfig.json"})
	require.NoError(t, err)
	boundary := []rebuildNamespaceRow{
		{"jsconfig.json", rebuildNamespaceRegular},
		{"held.ts", rebuildNamespaceRegular},
		{"live.ts", rebuildNamespaceRegular},
		{"app", rebuildNamespaceDirectory},
		{"app", rebuildNamespaceCloseExact},
		{"partial", rebuildNamespaceDirectory},
		{"partial", rebuildNamespaceCloseExact},
		{"vue", rebuildNamespaceDirectory},
		{"vue/tsconfig.json", rebuildNamespaceRegular},
		{"vue", rebuildNamespaceCloseExact},
		{"unknown", rebuildNamespaceDirectory},
		{"denied.ts", rebuildNamespaceDenied},
		{".", rebuildNamespaceCloseExact},
	}
	lease, digest := writeRebuildNpmCodecTestSidecar(t, boundary, row, partial)
	job := rebuildFileStages{workDir: lease, witness: store_pebble.Witness{FrozenInputs: store_pebble.HeadDigest(digest)}}
	deferred := []string{"bash", "vue"}
	for _, tc := range []struct {
		name, file, language, spec, prefix string
		variants, languages                []string
		proved                             bool
		cause                              error
	}{
		{name: "held caller with unknown namespace", file: "unknown/script.sh", language: "bash", spec: spec, languages: []string{"bash"}},
		{name: "supported caller with unknown namespace", file: "unknown/main.ts", language: "typescript", spec: spec, languages: deferred},
		{name: "held caller with nonportable namespace key", file: "bad:caller.vue", language: "vue", spec: spec, languages: []string{"vue"}},
		{name: "captured scope lacks the second config row", file: "partial/Host.vue", language: "vue", spec: spec, languages: []string{"vue"}},
		{name: "closed scope lists an uncaptured config", file: "vue/Host.vue", language: "vue", spec: spec, languages: []string{"vue"}},
		{name: "held caller uses native alias only", file: "app/Host.vue", language: "vue", spec: spec, variants: []string{"held"}, proved: true},
		{name: "held caller stops before invalid next candidate", file: "Host.vue", language: "vue", spec: "@bad", variants: []string{"held"}, proved: true},
		{name: "selected probe lacks a checked answer after held hit", file: "main.ts", language: "typescript", spec: "@pending", variants: []string{"held"}, languages: deferred},
		{name: "native probe lacks a checked answer", file: "Host.vue", language: "vue", spec: "@unproved", languages: []string{"vue"}},
		{name: "native probe cannot resolve a nonportable path", file: "Host.vue", language: "vue", spec: "@nativebad", cause: tsalias.ErrFrozenAliasPath},
		{name: "native probe cannot read a denied path", file: "Host.vue", language: "vue", spec: "@denied", cause: errRebuildResolverInputDenied},
		// ResolveFrozenAlias returns ("", nil), an authoritative no-alias answer,
		// when the frozen namespace cannot express an expanded candidate.
		{name: "alias probe withholds an invalid namespace key", file: "Host.vue", language: "vue", spec: "@invalid", proved: true},
		{name: "borrowed native config but no selected literal rows", file: "app/main.ts", language: "typescript", spec: spec, variants: []string{"held"}, languages: deferred},
		{name: "proved native and selected alias", file: "main.ts", language: "typescript", spec: spec, variants: []string{"held", "live"}, languages: []string{"vue"}, proved: true},
		{name: "raw and graph-prefixed alias paths", file: "main.ts", language: "typescript", spec: spec, prefix: "repo", variants: []string{"held", "repo/held", "live", "repo/live"}, languages: []string{"vue"}, proved: true},
		{name: "selected probe cannot resolve a nonportable path", file: "main.ts", language: "typescript", spec: "@bad", cause: tsalias.ErrFrozenAliasPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byPath := map[string]string{tc.file: tc.language, "held.ts": "vue"}
			graphFile := tc.file
			if tc.prefix != "" {
				graphFile = tc.prefix + "/" + tc.file
			}
			census := &rebuildExtractorCensus{admitted: uint64(len(byPath)), byPath: byPath, originByGraphPath: map[string]string{graphFile: tc.file}}
			observe := rebuildRelationImportObserver(t.Context(), job, census, deferred, tc.prefix)
			variants, languages, proved, err := observe(graphFile, tc.spec)
			if tc.cause != nil {
				require.ErrorIs(t, err, tc.cause)
				require.False(t, proved)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.proved, proved)
			require.Equal(t, tc.variants, variants.Paths)
			require.Empty(t, variants.NpmRewrites, "TS paths are not npm rewrites")
			require.Equal(t, tc.languages, languages)
		})
	}
}

func TestRebuildRelationImportObserverNpmProof(t *testing.T) {
	const caller = "main.ts"
	const held = "packages/member/index.ts"
	const spec = "member"
	left := int64(rebuildCppRawLimit)
	boundary := []rebuildNamespaceRow{
		{"package.json", rebuildNamespaceRegular},
		{"app", rebuildNamespaceDirectory},
		{"app", rebuildNamespaceClose}, // native walks configs, but cannot prove package.json absence
		{"packages", rebuildNamespaceDirectory},
		{"packages/member", rebuildNamespaceDirectory},
		{"packages/member/package.json", rebuildNamespaceRegular},
		{held, rebuildNamespaceRegular},
		{"packages/member", rebuildNamespaceCloseExact},
		{"packages", rebuildNamespaceCloseExact},
		{".", rebuildNamespaceCloseExact},
	}
	lease, digest := writeRebuildNpmCodecTestSidecar(t, boundary,
		rebuildNpmCodecTestRow(t, "package.json", `{"workspaces":["packages/*"],"dependencies":{"member":"npm:remote@1"}}`, &left),
		rebuildNpmCodecTestRow(t, "packages/member/package.json", `{"name":"member"}`, &left),
	)
	job := rebuildFileStages{workDir: lease, witness: store_pebble.Witness{FrozenInputs: store_pebble.HeadDigest(digest)}}
	deferred := []string{"custom", "vue"}
	for _, tc := range []struct {
		name, file, language, target, spec string
		variants, languages                []string
		proved, badCensus                  bool
	}{
		{"selected workspace falls back to npm alias", caller, "typescript", "custom", spec, []string{"./packages/member", "remote"}, []string{"custom"}, true, false},
		{"held TS-extension caller uses native npm only", caller, "custom", "custom", spec, []string{"./packages/member"}, nil, true, false},
		{"all supported keeps the workspace answer", caller, "typescript", "typescript", spec, []string{"./packages/member", "./packages/member"}, nil, true, false},
		{"native npm missing manifest proof widens to deferred languages", "app/main.ts", "typescript", "custom", "other", nil, deferred, false, false},
		{"selected npm missing manifest proof widens to deferred languages", "app/main.ts", "typescript", "custom", spec, nil, deferred, false, false},
		{"selected workspace probe rejects incomplete census", caller, "typescript", "custom", spec, nil, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byPath := map[string]string{held: tc.target, caller: "typescript"}
			byPath[tc.file] = tc.language
			census := &rebuildExtractorCensus{admitted: uint64(len(byPath)), byPath: byPath, originByGraphPath: map[string]string{tc.file: tc.file, caller: caller}}
			if tc.badCensus {
				census.admitted++
			}
			cohort := deferred
			if tc.target == "typescript" {
				cohort = nil
			}
			observe := rebuildRelationImportObserver(t.Context(), job, census, cohort, "")
			variants, languages, proved, err := observe(tc.file, tc.spec)
			if tc.badCensus {
				require.ErrorIs(t, err, errRebuildCallerAttribution)
				require.False(t, proved)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.proved, proved)
			require.Equal(t, tc.variants, variants.Paths)
			require.Equal(t, tc.variants, variants.NpmRewrites)
			require.Equal(t, tc.languages, languages)
			if !tc.proved {
				// Unproved ancestry must not poison a later caller.
				variants, languages, proved, err = observe(caller, spec)
				require.NoError(t, err)
				require.True(t, proved)
				require.Equal(t, []string{"./packages/member", "remote"}, variants.Paths)
				require.Equal(t, []string{"./packages/member", "remote"}, variants.NpmRewrites)
				require.Equal(t, []string{"custom"}, languages)
			}
		})
	}
}

func TestRebuildRelationImportObserverNpmBoundaries(t *testing.T) {
	const caller = "main.ts"
	census := &rebuildExtractorCensus{admitted: 1, byPath: map[string]string{caller: "typescript"}, originByGraphPath: map[string]string{caller: caller}}
	left := int64(rebuildCppRawLimit)
	for _, tc := range []struct {
		name, spec, manifest, detail string
		cause                        error
	}{
		{"invalid npm query", "invalid\x00specifier", `{}`, "invalid caller or specifier", errRebuildNpmInput},
		{"workspace glob depth", "pkg", `{"workspaces":["` + strings.Repeat("*/", 10_000) + `*"]}`, "workspace glob depth", filepath.ErrBadPattern},
		{"workspace glob work cap", "pkg", `{"workspaces":["*` + strings.Repeat("a", 5_000) + `"]}`, "workspace glob work cap", errRebuildResolverNamespace},
		{"workspace glob lacks a checked listing", "pkg", `{"workspaces":["unclosed/*"]}`, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lease, digest := writeRebuildNpmCodecTestSidecar(t, []rebuildNamespaceRow{
				{"package.json", rebuildNamespaceRegular},
				{strings.Repeat("a", 255), rebuildNamespaceDirectory},
				{"unclosed", rebuildNamespaceDirectory},
				{".", rebuildNamespaceCloseExact},
			}, rebuildNpmCodecTestRow(t, "package.json", tc.manifest, &left))
			job := rebuildFileStages{workDir: lease, witness: store_pebble.Witness{FrozenInputs: store_pebble.HeadDigest(digest)}}
			observe := rebuildRelationImportObserver(t.Context(), job, census, []string{"vue"}, "")
			_, languages, proved, err := observe(caller, tc.spec)
			require.False(t, proved)
			if tc.cause == nil {
				require.NoError(t, err)
				require.Equal(t, []string{"vue"}, languages)
				return
			}
			require.ErrorIs(t, err, tc.cause)
			require.ErrorContains(t, err, tc.detail)
		})
	}
}

func TestRebuildRelationWorkspaceRewritePaths(t *testing.T) {
	const spec = "@scope/pkg/mod"
	const target = "packages/pkg/mod.ts"
	const held = "packages/pkg/mod.tsx"
	for _, tc := range []struct {
		name, caller, rewrite string
		aliasHit              bool
	}{
		{"parent-relative", "packages/app/src/x/caller.ts", "../../../pkg/mod", false},
		{"same-directory", "packages/pkg/caller.ts", "./mod", false},
		{"original-alias-hit", "packages/app/src/x/caller.ts", "../../../pkg/mod", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := `"*": ["./*"], "@esc/*": ["../outside/*"], "real": ["./alias/live.ts"], "..x": ["./alias/live.ts"]`
			if tc.aliasHit {
				paths += `, "@scope/pkg/mod": ["./alias/live.ts"]`
			}
			config, err := tsalias.ParseFrozenAliasConfig([]byte(`{"compilerOptions":{"paths":{` + paths + `}}}`))
			require.NoError(t, err)
			left := int64(rebuildCppRawLimit)
			rows := []rebuildSidecarRow{
				rebuildNpmCodecTestRow(t, "package.json", `{"workspaces":["packages/*"], "dependencies":{"other":"npm:real@1"}}`, &left),
				rebuildNpmCodecTestRow(t, "packages/pkg/package.json", `{"name":"@scope/pkg"}`, &left),
			}
			for _, dir := range []string{"", "packages/", "packages/pkg/", "packages/app/", "packages/app/src/", "packages/app/src/x/"} {
				for _, name := range []string{"jsconfig.json", "tsconfig.json"} {
					fact := rebuildTSAliasFact{Kind: rebuildTSAliasConfig, Path: dir + name}
					if fact.Path == "tsconfig.json" {
						fact.Present, fact.Digest, fact.Config = true, rebuildDigest{1}, config
					}
					row, err := rebuildTSAliasConfigSidecarRow(fact)
					require.NoError(t, err)
					rows = append(rows, row)
				}
			}
			boundary := []rebuildNamespaceRow{
				{"package.json", rebuildNamespaceRegular}, {"tsconfig.json", rebuildNamespaceRegular}, {"mod.ts", rebuildNamespaceRegular},
				{"alias", rebuildNamespaceDirectory}, {"alias/live.ts", rebuildNamespaceRegular}, {"alias", rebuildNamespaceCloseExact},
				{"packages", rebuildNamespaceDirectory},
				{"packages/app", rebuildNamespaceDirectory}, {"packages/app/src", rebuildNamespaceDirectory}, {"packages/app/src/x", rebuildNamespaceDirectory},
				{"packages/app/src/x/caller.ts", rebuildNamespaceRegular}, {"packages/app/src/x", rebuildNamespaceCloseExact},
				{"packages/app/src", rebuildNamespaceCloseExact}, {"packages/app", rebuildNamespaceCloseExact},
				{"packages/pkg", rebuildNamespaceDirectory}, {"packages/pkg/package.json", rebuildNamespaceRegular},
				{target, rebuildNamespaceRegular}, {held, rebuildNamespaceRegular}, {"packages/pkg/caller.ts", rebuildNamespaceRegular},
				{"packages/pkg/..x.ts", rebuildNamespaceRegular},
				{"packages/pkg", rebuildNamespaceCloseExact}, {"packages", rebuildNamespaceCloseExact}, {".", rebuildNamespaceCloseExact},
			}
			lease, digest := writeRebuildNpmCodecTestSidecar(t, boundary, rows...)
			job := rebuildFileStages{workDir: lease, witness: store_pebble.Witness{FrozenInputs: store_pebble.HeadDigest(digest)}}
			byPath := map[string]string{tc.caller: "typescript", target: "typescript", held: "custom", "mod.ts": "typescript", "alias/live.ts": "typescript", "packages/pkg/..x.ts": "typescript"}
			file := "repo/" + tc.caller
			census := &rebuildExtractorCensus{admitted: uint64(len(byPath)), byPath: byPath, originByGraphPath: map[string]string{file: tc.caller}}
			observe := rebuildRelationImportObserver(t.Context(), job, census, []string{"custom"}, "repo")
			variants, _, proved, err := observe(file, spec)
			require.NoError(t, err)
			require.True(t, proved)
			require.Equal(t, []string{tc.rewrite, tc.rewrite}, variants.NpmRewrites)
			if tc.aliasHit {
				require.Contains(t, variants.Paths, "repo/alias/live")
			} else {
				require.Contains(t, variants.Paths, "repo/@scope/pkg/mod")
			}
			selection, err := resolver.NewFrameworkSynthesizerSelection(nil)
			require.NoError(t, err)
			rules := resolver.RebuildRelationClosureRules(selection, observe)
			e := &graph.Edge{From: file, To: "unresolved::import::" + spec, Kind: graph.EdgeImports, FilePath: file}
			var keys []string
			require.NoError(t, rules.Edge(e, nil, nil, false, func(kind store_pebble.RebuildRelationClosure, key string) error {
				if kind == store_pebble.RebuildRelationPath {
					keys = append(keys, key)
				}
				return nil
			}, func(store_pebble.RebuildRelationClosure, string, string) error { return nil }))
			for _, stem := range []string{"packages/pkg/mod", "repo/packages/pkg/mod"} {
				for _, suffix := range []string{"", ".ts", ".tsx"} {
					require.Contains(t, keys, "spec\x00"+stem+suffix)
				}
			}
			require.Contains(t, keys, "spec\x00"+tc.rewrite)
			for _, wrong := range []string{tc.rewrite + ".ts", tc.rewrite + ".tsx", "mod.ts", "repo/mod.ts", "packages/mod.ts"} {
				require.NotContains(t, keys, "spec\x00"+wrong)
			}
			variants, _, proved, err = observe(file, "other")
			require.NoError(t, err)
			require.True(t, proved)
			require.Equal(t, []string{"real", "real"}, variants.NpmRewrites)
			require.Contains(t, variants.Paths, "repo/alias/live", "still-bare rewrite must consult aliases")
			if tc.name == "same-directory" {
				variants, _, proved, err = observe(file, "@scope/pkg/..x")
				require.NoError(t, err)
				require.Contains(t, variants.Paths, "repo/alias/live", "dot-prefixed bare rewrite must consult aliases")
				require.True(t, proved)
				require.Equal(t, []string{"..x", "..x"}, variants.NpmRewrites)
			}
			_, _, proved, err = observe(file, "@esc/mod")
			require.ErrorIs(t, err, tsalias.ErrFrozenAliasPath)
			require.False(t, proved)
		})
	}
}

func TestRebuildRelationWorkspaceRewriteCheckout(t *testing.T) {
	const caller = "packages/app/src/x/caller.ts"
	const target = "packages/pkg/mod.ts"
	rebuildJSTSCheckoutCuts(t, false, map[string]string{
		"package.json":              `{"workspaces":["packages/*"]}`,
		"packages/pkg/package.json": `{"name":"@scope/pkg"}`,
		"tsconfig.json":             `{"compilerOptions":{"paths":{"*":["./*"]}}}`,
		caller:                      `import '@scope/pkg/mod';`,
		target:                      `export const real = 1;`,
		"mod.ts":                    `export const decoy = 2;`,
		"held.json":                 `{"held":true}`,
	}, func(s *store_pebble.Snapshot, _ store_pebble.Stage) {
		require.NotNil(t, s.GetNode(target))
		require.NotNil(t, s.GetNode("mod.ts"))
		require.Equal(t, []string{target}, rebuildJSTSCheckoutTargets(s.GetOutEdges(caller), graph.EdgeImports))
		checkRebuildHeldScope(t, s, caller, "")
		checkRebuildHeldScope(t, s, "mod.ts", "")
		// The deferred package manifest shares the target directory. That
		// conservative scope is independent of the elected import endpoint.
		require.NotNil(t, s.GetNode("packages/pkg/package.json"))
		checkRebuildHeldScope(t, s, target, "held-scope")
		var partial *store_pebble.ErrLinksNotAvailable
		require.ErrorAs(t, s.RequireRelationCoverageContext(t.Context(), []string{"json"}, []string{"held.json"}), &partial)
		require.Equal(t, []string{"json"}, partial.Languages)
	})
}

func TestRebuildRelationWorkspaceRewriteCheckoutNamed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip(errRebuildBuildUnsupported.Error())
	}
	const caller = "packages/coding-agent/src/use.ts"
	const pkg = "@earendil-works/pi-ai"
	for _, family := range []struct{ subpath, member string }{
		{"bedrock-provider", "bedrockProviderModule"},
		{"oauth", "getOAuthApiKey"},
		{"mcp", "getCatalogEntry"},
	} {
		for _, syntax := range []struct{ name, declaration string }{
			{"named import", `import { %s } from %q;`},
			{"named re-export", `export { %s } from %q;`},
			{"multiline named import", "import {\n  %s,\n} from %q;"},
		} {
			t.Run(family.subpath+"/"+syntax.name, func(t *testing.T) {
				// Given a workspace with package-root shims and source path aliases.
				root, src := rebuildInputFixture(t)
				for file, data := range map[string]string{
					"package.json":                        `{"name":"pi-workspace","private":true,"workspaces":["packages/*"]}`,
					"tsconfig.json":                       `{"extends":"./tsconfig.base.json","compilerOptions":{"paths":{"*":["./*"],"@earendil-works/pi-ai/bedrock-provider":["./packages/ai/src/bedrock-provider.ts"],"@earendil-works/pi-ai/oauth":["./packages/ai/src/oauth.ts"],"@earendil-works/pi-ai/mcp":["./packages/ai/src/mcp.ts"]}}}`,
					"tsconfig.base.json":                  `{"compilerOptions":{"module":"NodeNext","moduleResolution":"NodeNext"}}`,
					"packages/ai/package.json":            `{"name":"@earendil-works/pi-ai","type":"module","exports":{"./bedrock-provider":"./dist/bedrock-provider.js","./oauth":"./dist/oauth.js","./mcp":"./dist/mcp.js"}}`,
					"packages/ai/bedrock-provider.d.ts":   `export * from "./dist/bedrock-provider.js";`,
					"packages/ai/bedrock-provider.js":     `export * from "./dist/bedrock-provider.js";`,
					"packages/ai/src/bedrock-provider.ts": `export function bedrockProviderModule() { return 1; }`,
					"packages/ai/src/oauth.ts":            `export function getOAuthApiKey() { return 2; }`,
					"packages/ai/src/mcp.ts":              `export { getCatalogEntry } from "./mcp/index.js";`,
					"packages/ai/src/mcp/index.ts":        `export function getCatalogEntry() { return 3; }`,
					"held.json":                           `{"held":true}`,
					caller:                                fmt.Sprintf(syntax.declaration, family.member, pkg+"/"+family.subpath),
				} {
					writeRebuildTSAliasFixtureFile(t, root, file, data)
				}
				t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "false")
				native := builderOpenStore(t, "native")
				builderIndex(t, native, root)
				bindingEdges := func(r graph.Reader, prefix string) []string {
					var edges []*graph.Edge
					for _, from := range []string{caller, caller + "::" + family.member} {
						for _, e := range r.GetOutEdges(prefix + from) {
							if e.Kind != graph.EdgeImports && e.Kind != graph.EdgeReExports {
								continue
							}
							row := *e
							row.From = strings.TrimPrefix(row.From, prefix)
							row.To = strings.TrimPrefix(row.To, prefix)
							row.FilePath = strings.TrimPrefix(row.FilePath, prefix)
							edges = append(edges, &row)
						}
					}
					return builderRenderEdges(edges)
				}
				want := bindingEdges(native, builderRepoPrefix+"/")
				require.Len(t, want, 2, "Native must emit both binding-related edges")
				// When Full rebuilds the same checkout, then Relations and
				// reopened Search have the native import and re-export edges.
				rebuildJSTSCheckoutCutsAt(t, src, t.TempDir(), false, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
					require.Equal(t, want, bindingEdges(s, ""), "%v", stage)
				})
			})
		}
	}
}

func TestRebuildRelationWorkspaceRewriteCheckoutPointMiss(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip(errRebuildBuildUnsupported.Error())
	}
	const caller = "packages/app/use.ts"
	const target = "packages/ai/bedrock-provider.js"
	// Given a package-root module but no original graph point for its bare spec.
	rebuildJSTSCheckoutCuts(t, false, map[string]string{
		"package.json":             `{"workspaces":["packages/*"]}`,
		"packages/ai/package.json": `{"name":"@earendil-works/pi-ai"}`,
		"tsconfig.json":            `{"compilerOptions":{"paths":{"*":["./*"]}}}`,
		caller:                     `import { bedrockProviderModule } from "@earendil-works/pi-ai/bedrock-provider";`,
		target:                     `export function bedrockProviderModule() { return 1; }`,
	}, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
		// When selected main falls through to workspace lookup, then only
		// the module edge can reach the shim. The raw binding probe misses.
		require.NotNil(t, s.GetNode(target+"::bedrockProviderModule"))
		require.ElementsMatch(t, []string{target, "external::@earendil-works/pi-ai/bedrock-provider::bedrockProviderModule"},
			rebuildJSTSCheckoutTargets(s.GetOutEdges(caller), graph.EdgeImports), "%v", stage)
	})
}
