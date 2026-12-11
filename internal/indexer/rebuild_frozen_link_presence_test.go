package indexer

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

// A registered extractor can own an exact basename even when its extension
// suggests another language. The receipt, not the suffix, controls the cut.
type rebuildDeferredIndexExtractor struct{ *languages.JSONExtractor }

func (e rebuildDeferredIndexExtractor) Extensions() []string {
	return append(e.JSONExtractor.Extensions(), "index.ts")
}

func TestRebuildFrozenLinkCandidatePresence(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		name := "supported only"
		if mixed {
			name = "mixed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root, src := rebuildInputFixture(t)
			const caller = "app/main.ts"
			const first = "first/entry.json"
			const skipped = "first/big.json"
			const supportedSkip = "first/big.ts"
			const candidate = "packages/lib/index.ts"
			const alternate = "keep/entry.ts"
			for key, data := range map[string]string{
				caller:                      "export {}",
				first:                       `{"deferred": true}`,
				skipped:                     strings.Repeat(" ", 513),
				supportedSkip:               strings.Repeat(" ", 513),
				candidate:                   `{}`,
				alternate:                   "export {}",
				"packages/lib/keep.ts":      "export {}",
				"package.json":              `{"workspaces":["packages/*"],"dependencies":{"member":"npm:remote@1"}}`,
				"packages/lib/package.json": `{"name":"member"}`,
				"tsconfig.json": `{"compilerOptions":{"paths":{
					"@source":["first/entry.json","keep/entry.ts"],
					"@skip":["first/big.json","keep/entry.ts"],
					"@supportedSkip":["first/big.ts","keep/entry.ts"],
					"@denied":["denied/entry.ts","keep/entry.ts"]}}}`,
				"denied/entry.ts": "export {}",
			} {
				writeRebuildTSAliasFixtureFile(t, root, key, data)
			}
			reg := parser.NewRegistry()
			reg.Register(languages.NewTypeScriptExtractor())
			if mixed {
				reg.Register(rebuildDeferredIndexExtractor{languages.NewJSONExtractor()})
			}
			cfg := config.Default().Index
			cfg.MaxFileSize = 512
			idx := New(graph.New(), reg, cfg, zap.NewNop())
			t.Cleanup(idx.Close)
			idx.installRebuildParsePolicy(freezeRebuildParsePolicy(root, cfg))
			idx.SetRootPath(root)
			req := rebuildBuildRequest{Root: root, Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{1}}}
			err := withRebuildCheckoutBuildInputs(ctx, t.TempDir(), src, req, excludes.New([]string{"denied/"}), false,
				func(key string, mode fs.FileMode, member rebuildGitMember, raw *int64, emit func(rebuildSidecarRow) error) (rebuildCheckoutLeaf, error) {
					return idx.freezeRebuildCheckoutLeaf(ctx, src.FrozenRoot(), key, mode, member, nil, 1024, raw, emit)
				}, func(epoch rebuildCheckoutInputs, raw *int64, emit func(rebuildSidecarRow) error) (string, error) {
					return captureRebuildCheckoutResolverInputs(ctx, src, epoch, true, raw, emit)
				}, func(lease string, bound rebuildBuildRequest, inputs []rebuildInput) error {
					census := &rebuildExtractorCensus{admitted: uint64(len(inputs)), byPath: make(map[string]string)}
					store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
					for _, in := range inputs {
						facts, _, err := idx.loadRebuildFile(ctx, src, store, in, rebuildDigest{1}, rebuildTransformBounds{})
						require.NoError(t, err)
						census.byPath[in.Path] = facts.EffectiveLanguage
					}
					if mixed {
						require.Equal(t, "json", census.byPath[first])
						require.Equal(t, "json", census.byPath[candidate])
						require.Equal(t, "json", census.byPath["tsconfig.json"])
						require.Equal(t, "json", census.byPath["package.json"])
					} else {
						require.NotContains(t, census.byPath, first)
						require.NotContains(t, census.byPath, "tsconfig.json")
						require.NotContains(t, census.byPath, "package.json")
						require.Equal(t, "typescript", census.byPath[candidate])
					}
					require.NotContains(t, census.byPath, skipped)
					require.NotContains(t, census.byPath, supportedSkip)
					digest := rebuildDigest(bound.Witness.FrozenInputs)
					classifications := make(map[string]rebuildClassificationFact)
					require.NoError(t, visitRebuildInputSidecar(ctx, lease, digest, func(factRow rebuildSidecarRow) error {
						if factRow.Classification != nil {
							require.NoError(t, idx.checkRebuildClassification(string(factRow.Path), *factRow.Classification, idx.newContentAdmissionGate()))
							classifications[string(factRow.Path)] = *factRow.Classification
						}
						return nil
					}))
					require.Equal(t, mixed, rebuildHoldsOutCheckedSkip(classifications[skipped]))
					require.False(t, rebuildHoldsOutCheckedSkip(classifications[supportedSkip]))
					_, aliases, err := openRebuildResolverConfigFacts(ctx, lease, digest)
					require.NoError(t, err)
					ns, manifests, followed, err := openRebuildNpmManifestFacts(ctx, lease, digest)
					require.NoError(t, err)
					probe := rebuildObservedCandidateProbe(ns, census, classifications, nil)
					for _, key := range []string{first, skipped, candidate, supportedSkip} {
						present, err := ns.probeFile(key)
						require.NoError(t, err)
						require.True(t, present, "candidate physically present: %s", key)
						present, err = probe(key)
						require.NoError(t, err)
						require.Equal(t, !mixed || key == supportedSkip, present, key)
					}
					for spec, original := range map[string]string{"@source": first, "@skip": skipped, "@supportedSkip": "first/big"} {
						before, err := aliases.resolve(ns.probeFile, caller, spec)
						require.NoError(t, err)
						require.Equal(t, tsalias.FrozenAliasStem(original), before)
						want := before
						if mixed && spec != "@supportedSkip" {
							want = "keep/entry"
						}
						got, err := aliases.resolve(probe, caller, spec)
						require.NoError(t, err)
						require.Equal(t, want, got, spec)
					}
					_, err = aliases.resolve(probe, caller, "@denied")
					require.ErrorIs(t, err, errRebuildResolverInputDenied)
					glob, err := newRebuildWorkspaceGlob(ctx, ns)
					require.NoError(t, err)
					npm := newRebuildNpmLookupFromNamespace(ctx, ns, manifests, followed, glob, ns.probeFile)
					before, err := npm.rewrite(caller, "member")
					require.NoError(t, err)
					require.Equal(t, "../packages/lib", before)
					want := before
					if mixed {
						want = "remote"
					}
					npm = newRebuildNpmLookupFromNamespace(ctx, ns, manifests, followed, glob, probe)
					got, err := npm.rewrite(caller, "member")
					require.NoError(t, err)
					require.Equal(t, want, got)
					rewrite := rebuildExternalNpmRewrite(ctx, lease, digest, census, classifications, nil)
					got, err = rewrite(caller, "member")
					require.NoError(t, err)
					require.Equal(t, want, got)
					got, err = rewrite(caller, "member/keep")
					require.NoError(t, err)
					require.Equal(t, "../packages/lib/keep", got)
					build, _ := openRebuildTestFileStore(t)
					manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), []store_pebble.ManifestFile{{Path: caller, Kind: 'f', Language: "typescript"}}, store_pebble.Witness{
						Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile,
					}, rebuildTestIncarnation)
					require.NoError(t, err)
					head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), rebuildTestIncarnation, store_pebble.FullProfile)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, head.Close()) })
					_, err = head.PublishStage(ctx, manifest)
					require.NoError(t, err)
					require.NoError(t, build.AddParsedFile("", store_pebble.ParseFacts{File: graph.FileMetaRow{FilePath: caller, NodeCount: 1}, EffectiveLanguage: "typescript", Nodes: []*graph.Node{{ID: caller, FilePath: caller, Kind: graph.KindFile, Language: "typescript"}}}))
					files, err := build.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, rebuildTestIncarnation)
					require.NoError(t, err)
					base, err := build.RetainFileGraph(ctx, files)
					require.NoError(t, err)
					_, err = head.PublishStage(ctx, files)
					require.NoError(t, err)
					require.NoError(t, build.IsolateRebuildLinks(ctx))
					rewrite = rebuildExternalNpmRewrite(ctx, lease, digest, census, classifications, build)
					got, err = rewrite(caller, "member")
					require.NoError(t, err)
					require.Equal(t, want, got)
					got, err = rewrite(caller, "member/keep")
					require.NoError(t, err)
					require.Equal(t, "../packages/lib/keep", got)
					var deferred []string
					if mixed {
						deferred = []string{"json"}
						_, err := resolveRebuildAffectedCandidate(ctx, build, ns, census, classifications, "not-admitted.ts", "@source", "ts-alias", func(probe func(string) (bool, error)) (string, error) {
							stem, err := aliases.resolve(probe, caller, "@source")
							return string(stem), err
						})
						require.ErrorIs(t, err, errRebuildCallerAttribution)
					}
					require.NoError(t, build.RestoreRebuildDeclarations(ctx))
					require.NoError(t, build.CheckRebuildIsolationCoverage(deferred))
					relations, err := build.PrepareRelations(ctx, t.TempDir(), base, nil)
					require.NoError(t, err)
					_, err = head.PublishStage(ctx, relations)
					require.NoError(t, err)
					snap := head.OpenSnapshot()
					defer func() { require.NoError(t, snap.Close()) }()
					if mixed {
						var unavailable *store_pebble.ErrLinksNotAvailable
						require.ErrorAs(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{caller}), &unavailable)
						require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{FilePath: caller, SupportedLanguage: "typescript", DeferredLanguage: "json", Cause: "npm-candidate", Count: 1}}, unavailable.Affected)
					} else {
						require.NoError(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{caller}))
					}
					return nil
				})
			require.NoError(t, err)
		})
	}
}

func TestRebuildImportIsolationCheckedSkip(t *testing.T) {
	ctx := t.Context()
	const caller = "caller.ts"
	const target = "targét.ts"
	const rawTarget = "targe\u0301t.ts"
	const held = "targét.js"
	const unrelated = "unrelated.ts"
	build, lease := openRebuildTestFileStore(t)
	// The checked skip uses a raw path distinct from its graph key, so a
	// direct classifications[file] lookup cannot mask a broken origin lookup.
	classifications := map[string]rebuildClassificationFact{rawTarget: {Language: "typescript", Size: 513, MaxFileSize: 512}}
	require.True(t, classifications[rawTarget].sizeSkipped())
	census := &rebuildExtractorCensus{byPath: map[string]string{}, byID: map[string]uint64{}, originByGraphPath: map[string]string{}}
	require.NoError(t, recordRebuildGraphPath(census.originByGraphPath, rawTarget))
	require.Equal(t, rawTarget, census.originByGraphPath[target])
	var manifestFiles []store_pebble.ManifestFile
	for _, file := range []string{caller, target, held, unrelated} {
		language := "typescript"
		if file == held {
			language = "vue"
		}
		if file == target {
			// A checked skip has a node and classification, but no admitted
			// parse leaf or parsed metadata row in the Manifest.
			n := rebuildCheckedSkipNode(rawTarget, classifications[rawTarget])
			require.NotNil(t, n)
			require.NoError(t, build.AddRebuildSelectedSkip(n))
			continue
		}
		require.NoError(t, recordRebuildGraphPath(census.originByGraphPath, file))
		census.admitted++
		census.byPath[file] = language
		census.byID[language]++
		manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: file, Kind: 'f', Language: language})
		n := &graph.Node{ID: file, FilePath: file, Kind: graph.KindFile, Language: language}
		facts := store_pebble.ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, EffectiveLanguage: language, Nodes: []*graph.Node{n}}
		if file == caller {
			facts.Edges = []*graph.Edge{{From: caller, To: "unresolved::import::./" + held, Kind: graph.EdgeImports, FilePath: caller, Line: 1}}
		}
		if file == held {
			facts.Nodes = append(facts.Nodes, &graph.Node{ID: "nonfile.ts", Name: "Nonfile", FilePath: held, Kind: graph.KindFunction, Language: "vue"})
			facts.File.NodeCount++
			require.NoError(t, build.AddRebuildDeferredFile("", facts, func(string) (bool, error) { return true, nil }))
		} else {
			require.NoError(t, build.AddParsedFileSelected("", facts, func(string) (bool, error) { return true, nil }, true))
		}
	}
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifestFiles, store_pebble.Witness{
		Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
	}, rebuildTestIncarnation)
	require.NoError(t, err)
	head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), rebuildTestIncarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	files, err := build.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, rebuildTestIncarnation)
	require.NoError(t, err)
	base, err := build.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, files)
	require.NoError(t, err)
	require.NoError(t, build.IsolateRebuildLinks(ctx))
	view := build.RebuildView()
	lang, err := rebuildHeldImportPoint(ctx, view, "nonfile.ts", true)
	require.NoError(t, err)
	require.Empty(t, lang, "a held non-file must not satisfy a file probe")
	lang, err = rebuildHeldImportPoint(ctx, view, "nonfile.ts", false)
	require.NoError(t, err)
	require.Equal(t, "vue", lang)
	opts := rebuildTestLinkOptions(t)
	opts.ScratchParent = lease
	require.NoError(t, resolver.RunRebuildMain(ctx, build, opts, resolver.RebuildMainInputs{
		SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) { return page, nil },
		HeldImportPoint: func(id string, file bool) (string, error) {
			return rebuildHeldImportPoint(ctx, view, id, file)
		},
		MarkImportIsolation: func(caller, event, file, deferred, cause string) error {
			return markRebuildImportIsolation(ctx, build, census, classifications, caller, event, file, deferred, cause)
		},
	}))
	var bound []string
	require.NoError(t, view.VisitEdges(ctx, func(e *graph.Edge) error {
		if e.From == caller && e.Kind == graph.EdgeImports {
			bound = append(bound, e.To)
		}
		return nil
	}))
	require.Equal(t, []string{target}, bound)
	require.NoError(t, build.RestoreRebuildDeclarations(ctx))
	require.NoError(t, build.CheckRebuildIsolationCoverage([]string{"vue"}))
	relations, err := build.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	snap := head.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	var missing *store_pebble.ErrLinksNotAvailable
	require.ErrorAs(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{target}), &missing)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{FilePath: target, SupportedLanguage: "typescript", DeferredLanguage: "vue", Cause: "held-endpoint", Count: 1}}, missing.Affected)
	require.ErrorAs(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, nil), &missing)
	require.ElementsMatch(t, []store_pebble.RebuildIsolationAffectedScope{
		{FilePath: caller, SupportedLanguage: "typescript", DeferredLanguage: "vue", Cause: "held-endpoint", Count: 1},
		{FilePath: target, SupportedLanguage: "typescript", DeferredLanguage: "vue", Cause: "held-endpoint", Count: 1},
	}, missing.Affected)
	require.NoError(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{unrelated}))
}

func TestRebuildHeldHostMissingIncoming(t *testing.T) {
	for _, tc := range []struct {
		name, host, deferred, target, cause string
		kind                                graph.EdgeKind
		coarse, nestedConfig, workspace     bool
	}{
		{name: "Vue emitted source", host: "Foo.vue", deferred: "vue", target: "import::./util.js", cause: "held-endpoint", kind: graph.EdgeImports},
		{name: "Svelte symbol", host: "Foo.svelte", deferred: "svelte", target: "import::./util::Run", cause: "held-endpoint", kind: graph.EdgeImports},
		{name: "Astro name", host: "Foo.astro", deferred: "astro", target: "Run", cause: "held-endpoint", kind: graph.EdgeCalls},
		{name: "HTML script name", host: "Foo.html", deferred: "html", target: "Run", cause: "held-endpoint", kind: graph.EdgeCalls},
		{name: "unproved alias", host: "uncovered/Foo.vue", deferred: "vue", target: "import::@unknown", cause: "ts-alias", kind: graph.EdgeImports, coarse: true},
		{name: "uncaptured nested jsconfig", host: "uncovered/Foo.vue", deferred: "vue", target: "import::@alias", cause: "ts-alias", kind: graph.EdgeImports, coarse: true, nestedConfig: true},
		{name: "workspace rewrite", host: "custom.ts", deferred: "custom", target: "import::pkg", cause: "held-endpoint", kind: graph.EdgeImports, workspace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			build, lease := openRebuildTestFileStore(t)
			census := &rebuildExtractorCensus{byPath: map[string]string{}, byID: map[string]uint64{}, originByGraphPath: map[string]string{}}
			var manifestFiles []store_pebble.ManifestFile
			for _, file := range []string{tc.host, "util.ts", "unrelated.ts", "other.go"} {
				language := "typescript"
				switch file {
				case tc.host:
					language = tc.deferred
				case "other.go":
					language = "go"
				}
				census.admitted++
				census.byPath[file] = language
				census.byID[language]++
				require.NoError(t, recordRebuildGraphPath(census.originByGraphPath, file))
				manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: file, Kind: 'f', Language: language})
				nodes := []*graph.Node{{ID: file, FilePath: file, Kind: graph.KindFile, Language: language}}
				switch file {
				case "util.ts":
					nodes = append(nodes, &graph.Node{ID: file + "::Run", Name: "Run", FilePath: file, Kind: graph.KindFunction, Language: language})
				case "unrelated.ts":
					// A same name but wrong kind is not a possible function target.
					nodes = append(nodes, &graph.Node{ID: file + "::Run", Name: "Run", FilePath: file, Kind: graph.KindField, Language: language})
				}
				facts := store_pebble.ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}, EffectiveLanguage: language, Nodes: nodes}
				keep := func(string) (bool, error) { return true, nil }
				if file == tc.host {
					for _, line := range []int{1, 2} {
						e := &graph.Edge{From: file, To: "unresolved::" + tc.target, Kind: tc.kind, FilePath: file, Line: line}
						facts.Edges = append(facts.Edges, e, e) // same raw identity, different input occurrence
					}
					require.NoError(t, build.AddRebuildDeferredFile("", facts, keep))
				} else {
					require.NoError(t, build.AddParsedFileSelected("", facts, keep, true))
				}
			}
			manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifestFiles, store_pebble.Witness{
				Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
			}, rebuildTestIncarnation)
			require.NoError(t, err)
			head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), rebuildTestIncarnation, store_pebble.FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, head.Close()) })
			_, err = head.PublishStage(ctx, manifest)
			require.NoError(t, err)
			files, err := build.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, rebuildTestIncarnation)
			require.NoError(t, err)
			base, err := build.RetainFileGraph(ctx, files)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, files)
			require.NoError(t, err)
			require.NoError(t, build.IsolateRebuildLinks(ctx))
			if tc.nestedConfig || tc.workspace {
				var ns rebuildResolverNamespace
				for _, r := range []rebuildNamespaceRow{
					{key: "tsconfig.json", kind: rebuildNamespaceRegular},
					{key: "uncovered", kind: rebuildNamespaceDirectory},
					{key: "uncovered/Foo.vue", kind: rebuildNamespaceRegular},
					{key: "uncovered/jsconfig.json", kind: rebuildNamespaceRegular},
					{key: "uncovered", kind: rebuildNamespaceCloseExact},
					{key: "util.ts", kind: rebuildNamespaceRegular},
					{key: ".", kind: rebuildNamespaceCloseExact},
				} {
					require.NoError(t, ns.add(r))
				}
				require.NoError(t, ns.freeze())
				config, err := tsalias.ParseFrozenAliasConfig([]byte(`{"compilerOptions":{"paths":{"@alias":["util.ts"]}}}`))
				require.NoError(t, err)
				aliases := rebuildTSAliasConfigs{
					"jsconfig.json": {},
					"tsconfig.json": {Config: config},
				}
				alias := func(file, spec string) (string, bool, error) {
					return resolveRebuildHeldHostAlias(&ns, aliases, file, spec)
				}
				if tc.nestedConfig {
					stem, known, err := alias(tc.host, "@alias")
					require.NoError(t, err)
					require.False(t, known)
					require.Empty(t, stem)
				}
				rewrite := func(file, spec string) (string, bool, error) {
					require.True(t, tc.workspace)
					require.Equal(t, tc.host, file)
					require.Equal(t, "pkg", spec)
					return "./util", true, nil
				}
				opts := rebuildTestLinkOptions(t)
				opts.ScratchParent = lease
				require.NoError(t, resolver.ObserveRebuildHeldHostTargets(ctx, build.RebuildView(), opts, alias, rewrite, nil,
					func(file, deferred, cause, event string) error {
						language := census.byPath[file]
						if !rebuildLinkedExtractor(language) {
							return nil
						}
						return build.MarkRebuildIsolationAffected(ctx, store_pebble.RebuildIsolationAffectedScope{
							FilePath: file, SupportedLanguage: language, DeferredLanguage: deferred, Cause: cause,
						}, event)
					}))
			} else {
				require.NoError(t, runRebuildFrozenMain(ctx, lease, rebuildDigest{}, build, census, nil, rebuildTestLinkOptions(t), false))
			}
			var live []*graph.Edge
			require.NoError(t, build.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
				live = append(live, e)
				return nil
			}))
			require.Empty(t, live, "held observations must not create live edges")
			require.NoError(t, build.RestoreRebuildDeclarations(ctx))
			require.NoError(t, build.CheckRebuildIsolationCoverage([]string{tc.deferred}))
			relations, err := build.PrepareRelations(ctx, t.TempDir(), base, nil)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, relations)
			require.NoError(t, err)
			snap := head.OpenSnapshot()
			defer func() { require.NoError(t, snap.Close()) }()
			count := uint64(2)
			if tc.coarse {
				count = 1 // one uncertainty per language, not one whole-corpus write per site
			}
			var missing *store_pebble.ErrLinksNotAvailable
			check := func(file string) {
				require.ErrorAs(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{file}), &missing)
				require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{{FilePath: file, SupportedLanguage: "typescript", DeferredLanguage: tc.deferred, Cause: tc.cause, Count: count}}, missing.Affected)
			}
			check("util.ts")
			if tc.coarse {
				check("unrelated.ts")
			} else {
				require.NoError(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{"unrelated.ts"}))
			}
			require.NoError(t, snap.RequireRelationCoverageContext(ctx, []string{"go"}, []string{"other.go"}))
		})
	}
}

func TestRebuildHeldHostFrozenNpmGuards(t *testing.T) {
	const binding = "unresolved::import::pkg/entry::Run"
	const workspaceFile = "packages/member/entry.ts"
	const undeclared = "local/index.ts"
	const declared = "vendor/remote/index.ts"
	const contract = "sdk.ts"
	const prefix = "package.ts"
	const scoped = "lib/tool/run.ts"
	const wrongDir = "wrong/run.ts"
	const ignored = "ignored.ts"
	const goFile = "other.go"
	const deferred = "custom"
	for _, tc := range []struct {
		name, host string
		sites      []graph.Edge
		exact      []string
		coarse     bool
	}{
		{
			name: "checked workspace and dependency facts", host: "custom.ts",
			sites: []graph.Edge{
				{Kind: graph.EdgeImports, To: "unresolved::import::pkg/entry"},
				{Kind: graph.EdgeImports, To: "unresolved::import::local"},
				{Kind: graph.EdgeImports, To: "unresolved::import::remote"},
				{Kind: graph.EdgeImports, To: "unresolved::import::example.test/sdk/tool"},
				{Kind: graph.EdgeImports, To: "unresolved::import::alias/sub"},
				{Kind: graph.EdgeCalls, To: "unresolved::extern::example.test/tool::Run"},
				{Kind: graph.EdgeTests, To: "unresolved::import::./ignored"},
			},
			exact: []string{workspaceFile, undeclared, contract, prefix, scoped},
		},
		{
			// Given a held caller with a bare binding point miss, the raw workspace
			// probes must miss without widening coverage or poisoning the next site.
			name: "qualified workspace miss preserves held scope", host: "custom.ts",
			sites: []graph.Edge{
				{Kind: graph.EdgeImports, To: binding},
				{Kind: graph.EdgeImports, To: "unresolved::import::local"},
			},
			exact: []string{undeclared},
		},
		{
			name: "unproved rewrite marks one coarse scope including Go", host: "app/custom.ts",
			sites: []graph.Edge{
				{Kind: graph.EdgeImports, To: "unresolved::import::unknown-one"},
				{Kind: graph.EdgeImports, To: "unresolved::import::unknown-two"},
			},
			coarse: true,
		},
		{
			name: "unproved external check cannot exclude directory", host: "app/nested/custom.ts",
			sites: []graph.Edge{{Kind: graph.EdgeImports, To: "unresolved::import::alias/remote"}},
			exact: []string{declared, prefix},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sites[0].To == binding && !filepath.IsLocal(filepath.FromSlash("packages/member/entry::Run.ts")) {
				t.Skip("the npm query rejects this colon path before the namespace probe")
			}
			ctx := t.Context()
			build, _ := openRebuildTestFileStore(t)
			boundary := []rebuildNamespaceRow{
				{"package.json", rebuildNamespaceRegular},
				{"packages", rebuildNamespaceDirectory},
				{"packages/member", rebuildNamespaceDirectory},
				{"packages/member/package.json", rebuildNamespaceRegular},
				{workspaceFile, rebuildNamespaceRegular},
				{"packages/member", rebuildNamespaceCloseExact},
				{"packages", rebuildNamespaceCloseExact},
				{"app", rebuildNamespaceDirectory},
				{"app/nested", rebuildNamespaceDirectory},
				{"app/nested/package.json", rebuildNamespaceRegular},
				{"local", rebuildNamespaceDirectory},
				{undeclared, rebuildNamespaceRegular},
				{"local", rebuildNamespaceCloseExact},
				{"vendor", rebuildNamespaceDirectory},
				{"vendor/remote", rebuildNamespaceDirectory},
				{declared, rebuildNamespaceRegular},
				{"vendor/remote", rebuildNamespaceCloseExact},
				{"vendor", rebuildNamespaceCloseExact},
				{"lib", rebuildNamespaceDirectory},
				{"lib/tool", rebuildNamespaceDirectory},
				{scoped, rebuildNamespaceRegular},
				{"lib/tool", rebuildNamespaceCloseExact},
				{"lib", rebuildNamespaceCloseExact},
				{"wrong", rebuildNamespaceDirectory},
				{wrongDir, rebuildNamespaceRegular},
				{"wrong", rebuildNamespaceCloseExact},
				{contract, rebuildNamespaceRegular},
				{prefix, rebuildNamespaceRegular},
				{ignored, rebuildNamespaceRegular},
				{goFile, rebuildNamespaceRegular},
			}
			census := &rebuildExtractorCensus{byPath: map[string]string{}, byID: map[string]uint64{}, originByGraphPath: map[string]string{}}
			var manifestFiles []store_pebble.ManifestFile
			live := []string{workspaceFile, undeclared, declared, contract, prefix, scoped, wrongDir, ignored, goFile}
			keep := func(string) (bool, error) { return true, nil }
			for _, file := range append([]string{tc.host}, live...) {
				language := "typescript"
				switch file {
				case tc.host:
					language = deferred
				case goFile:
					language = "go"
				}
				require.NoError(t, recordRebuildGraphPath(census.originByGraphPath, file))
				census.admitted++
				census.byPath[file] = language
				census.byID[language]++
				manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: file, Kind: 'f', Language: language})
				nodes := []*graph.Node{{ID: file, FilePath: file, Kind: graph.KindFile, Language: language}}
				switch file {
				case contract:
					nodes = append(nodes, &graph.Node{ID: "dep::example.test/sdk", Name: "example.test/sdk", FilePath: file, Kind: graph.KindContract, Language: "contract"})
				case prefix:
					nodes = append(nodes, &graph.Node{ID: file + "::pkg", Name: "pkg", QualName: "@scope/actual", FilePath: file, Kind: graph.KindPackage, Language: language})
				case scoped, wrongDir:
					nodes = append(nodes, &graph.Node{ID: file + "::Run", Name: "Run", FilePath: file, Kind: graph.KindFunction, Language: language})
				}
				facts := store_pebble.ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}, EffectiveLanguage: language, Nodes: nodes}
				if file == tc.host {
					for i, site := range tc.sites {
						site.From, site.FilePath, site.Line = file, file, i+1
						facts.Edges = append(facts.Edges, &site)
					}
					require.NoError(t, build.AddRebuildDeferredFile("", facts, keep))
				} else {
					require.NoError(t, build.AddParsedFileSelected("", facts, keep, true))
				}
			}
			boundary = append(boundary,
				rebuildNamespaceRow{tc.host, rebuildNamespaceRegular},
				rebuildNamespaceRow{"app/nested", rebuildNamespaceCloseExact},
				// Proves config walk order, but not exact absence of app/package.json.
				rebuildNamespaceRow{"app", rebuildNamespaceClose},
				rebuildNamespaceRow{".", rebuildNamespaceCloseExact},
			)
			left := int64(rebuildCppRawLimit)
			lease, digest := writeRebuildNpmCodecTestSidecar(t, boundary,
				rebuildNpmCodecTestRow(t, "package.json", `{"workspaces":["packages/*"],"dependencies":{"remote":"^1.0.0","alias":"npm:@scope/actual@1"}}`, &left),
				rebuildNpmCodecTestRow(t, "packages/member/package.json", `{"name":"pkg"}`, &left),
				rebuildNpmCodecTestRow(t, "app/nested/package.json", `{"dependencies":{"alias":"npm:@scope/actual@1"}}`, &left),
			)
			manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), manifestFiles, store_pebble.Witness{
				Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
				FrozenInputs: store_pebble.HeadDigest(digest),
			}, rebuildTestIncarnation)
			require.NoError(t, err)
			head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), rebuildTestIncarnation, store_pebble.FullProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, head.Close()) })
			_, err = head.PublishStage(ctx, manifest)
			require.NoError(t, err)
			files, err := build.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, rebuildTestIncarnation)
			require.NoError(t, err)
			base, err := build.RetainFileGraph(ctx, files)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, files)
			require.NoError(t, err)
			require.NoError(t, build.IsolateRebuildLinks(ctx))
			require.NoError(t, runRebuildFrozenMain(ctx, lease, digest, build, census, nil, rebuildTestLinkOptions(t), false))
			view := build.RebuildView()
			for _, file := range live {
				n, err := view.Node(ctx, file)
				require.NoError(t, err)
				require.NotNil(t, n, file)
			}
			var edges []*graph.Edge
			require.NoError(t, view.VisitEdges(ctx, func(e *graph.Edge) error {
				edges = append(edges, e)
				return nil
			}))
			require.Empty(t, edges, "held sites must not create live edges")
			require.NoError(t, build.RestoreRebuildDeclarations(ctx))
			require.NoError(t, build.CheckRebuildIsolationCoverage([]string{deferred}))
			relations, err := build.PrepareRelations(ctx, t.TempDir(), base, nil)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, relations)
			require.NoError(t, err)
			snap := head.OpenSnapshot()
			defer func() { require.NoError(t, snap.Close()) }()
			paths, cause := tc.exact, "held-endpoint"
			if tc.coarse {
				paths, cause = live, "npm-candidate"
			}
			var want []store_pebble.RebuildIsolationAffectedScope
			for _, file := range paths {
				want = append(want, store_pebble.RebuildIsolationAffectedScope{
					FilePath: file, SupportedLanguage: census.byPath[file], DeferredLanguage: deferred, Cause: cause, Count: 1,
				})
			}
			var missing *store_pebble.ErrLinksNotAvailable
			require.ErrorAs(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript", "go"}, nil), &missing)
			require.ElementsMatch(t, want, missing.Affected)
		})
	}
}

func TestRebuildHeldHostAliasGuards(t *testing.T) {
	config, err := tsalias.ParseFrozenAliasConfig([]byte(`{"compilerOptions":{"paths":{
		"@alias":["util.ts"],"@unlisted":["open/missing.ts"],"@invalid":["../escape.ts"]}}}`))
	require.NoError(t, err)
	for _, tc := range []struct {
		name, caller, spec string
		stem               string
		missingConfig      bool
	}{
		{name: "skip node_modules ancestry", caller: "node_modules/pkg/Host.vue", spec: "@alias", stem: "util"},
		{name: "unclosed ancestor", caller: "open/Host.vue", spec: "@alias"},
		{name: "config name is a directory", caller: "closed/Host.vue", spec: "@alias", stem: "util"},
		{name: "unproved config", caller: "Host.vue", spec: "@alias", missingConfig: true},
		{name: "unproved candidate", caller: "Host.vue", spec: "@unlisted"},
		{name: "nonportable candidate", caller: "Host.vue", spec: "@invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ns rebuildResolverNamespace
			for _, row := range []rebuildNamespaceRow{
				{"tsconfig.json", rebuildNamespaceRegular},
				{"util.ts", rebuildNamespaceRegular},
				{"node_modules", rebuildNamespaceDirectory},
				{"open", rebuildNamespaceDirectory},
				{"closed", rebuildNamespaceDirectory},
				{"closed/jsconfig.json", rebuildNamespaceDirectory},
				{"closed", rebuildNamespaceCloseExact},
				{".", rebuildNamespaceCloseExact},
			} {
				require.NoError(t, ns.add(row))
			}
			require.NoError(t, ns.freeze())
			aliases := rebuildTSAliasConfigs{"jsconfig.json": {}}
			if !tc.missingConfig {
				aliases["tsconfig.json"] = rebuildTSAliasFact{Config: config}
			}
			stem, known, err := resolveRebuildHeldHostAlias(&ns, aliases, tc.caller, tc.spec)
			require.NoError(t, err)
			require.Equal(t, tc.stem, stem)
			require.Equal(t, tc.stem != "", known)
		})
	}
}
