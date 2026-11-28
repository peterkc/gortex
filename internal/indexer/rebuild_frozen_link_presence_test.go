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
	const target = "target.ts"
	const held = "target.js"
	const unrelated = "unrelated.ts"
	build, _ := openRebuildTestFileStore(t)
	var manifestFiles []store_pebble.ManifestFile
	for _, file := range []string{caller, target, held, unrelated} {
		language := "typescript"
		if file == held {
			language = "vue"
		}
		manifestFiles = append(manifestFiles, store_pebble.ManifestFile{Path: file, Kind: 'f', Language: language})
		if file == target {
			require.NoError(t, build.AddRebuildSelectedSkip(&graph.Node{ID: file, FilePath: file, Kind: graph.KindFile, Language: language}))
			continue
		}
		n := &graph.Node{ID: file, FilePath: file, Kind: graph.KindFile, Language: language}
		facts := store_pebble.ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, EffectiveLanguage: language, Nodes: []*graph.Node{n}}
		if file == caller {
			facts.Edges = []*graph.Edge{{From: caller, To: "unresolved::import::./target.js", Kind: graph.EdgeImports, FilePath: caller, Line: 1}}
		}
		if file == held {
			facts.Nodes = append(facts.Nodes, &graph.Node{ID: "nonfile.ts", Name: "Nonfile", FilePath: held, Kind: graph.KindFunction, Language: "vue"})
			facts.File.NodeCount++
			require.NoError(t, build.AddRebuildDeferredFile("", facts, func(string) (bool, error) { return true, nil }))
		} else {
			require.NoError(t, build.AddParsedFile("", facts))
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
	census := &rebuildExtractorCensus{byPath: map[string]string{caller: "typescript", unrelated: "typescript"}}
	classifications := map[string]rebuildClassificationFact{target: {Language: "typescript", Size: 513, MaxFileSize: 512}}
	require.True(t, classifications[target].sizeSkipped())
	require.NoError(t, resolver.RunRebuildMain(ctx, build, rebuildTestLinkOptions(t), resolver.RebuildMainInputs{
		SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) { return page, nil },
		HeldImportPoint: func(id string, file bool) (string, error) {
			return rebuildHeldImportPoint(ctx, view, id, file)
		},
		MarkImportIsolation: func(caller, event, file, deferred, cause string) error {
			return markRebuildImportIsolation(ctx, build, census, classifications, caller, event, file, deferred, cause)
		},
	}))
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
	require.NoError(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{unrelated}))
}
