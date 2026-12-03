package indexer

import (
	"context"
	"embed"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

//go:embed testdata/rebuild_p1_storage_modules
var p1StorageModuleInputs embed.FS

const p1StorageModulesIncarnation = "0198abcd-0123-7abc-8def-000000000005"

// buildP1StorageModulesHead uses independent input files and does not seed
// a parse cache. The observer reads the published cut before its ACK.
func buildP1StorageModulesHead(t *testing.T, observe p1StorageCut) (*store_pebble.Head, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the staged worker refuses Windows publication before starting a build")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root, src := rebuildInputFixture(t)
	for _, file := range []struct{ input, path string }{
		{"go.mod.txt", "go.mod"},
		{"package.json", "package.json"},
		{"packages/member/package.json", "packages/member/package.json"},
		{"packages/other/package.json", "packages/other/package.json"},
		{"probe.go", "probe.go"},
	} {
		raw, err := p1StorageModuleInputs.ReadFile("testdata/rebuild_p1_storage_modules/" + file.input)
		require.NoError(t, err)
		target := filepath.Join(root, filepath.FromSlash(file.path))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))
		require.NoError(t, os.WriteFile(target, raw, 0o600))
	}
	cfg := config.Default().Index
	modules, clones := true, false
	cfg.Coverage.Modules.Enabled = &modules
	cfg.Coverage.Clones.Enabled = &clones
	cfg.SkipUntrackedAssets = false
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	const profile = store_pebble.FullProfile
	req := rebuildBuildRequest{
		Root: root, Incarnation: p1StorageModulesIncarnation,
		ParseDir: t.TempDir(), ParseLimit: 1 << 20,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}, "json": {2}},
		Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: profile, Stage: store_pebble.StageManifest},
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "0")
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "")
	headDir := filepath.Join(t.TempDir(), "head")
	head, err := store_pebble.OpenHead(headDir, req.Incarnation, profile)
	require.NoError(t, err)
	ok := false
	t.Cleanup(func() {
		if !ok {
			require.NoError(t, head.Close())
		}
	})
	var published []store_pebble.Stage
	err = idx.runRebuildCheckout(ctx, src, req, excludes.New(nil), false,
		exe, []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), headDir,
		func(ctx context.Context, offer store_pebble.StageTables) error {
			digest, err := head.PublishStage(ctx, offer)
			if err != nil {
				return err
			}
			published = append(published, offer.Witness.Stage)
			if observe != nil {
				return observe(ctx, head, offer, digest)
			}
			return nil
		})
	require.NoError(t, err, "module fixture; published %v", published)
	require.Equal(t, p1StorageStages[:], published)
	ok = true
	return head, headDir
}

func TestRebuildP1StorageModules(t *testing.T) {
	t.Run("admission", func(t *testing.T) {
		var cuts []*p1StorageSnapshot
		head, _ := buildP1StorageModulesHead(t, captureP1StorageCuts(t, &cuts))
		defer func() {
			for _, cut := range cuts {
				require.NoError(t, cut.close())
			}
			require.NoError(t, head.Close())
		}()
		for _, cut := range cuts {
			s, ctx := cut.snap, t.Context()
			w, err := s.Publication()
			require.NoError(t, err)
			require.Equal(t, cut.stage, w.Stage)
			require.Equal(t, store_pebble.FullProfile, w.Profile)
			switch w.Stage {
			case store_pebble.StageManifest:
				var paths []string
				require.NoError(t, s.ManifestFiles(ctx, func(f store_pebble.ManifestFile) error {
					paths = append(paths, f.Path)
					return nil
				}))
				// go.mod is checked root evidence, not a parse leaf.
				require.Equal(t, []string{"package.json", "packages/member/package.json", "packages/other/package.json", "probe.go"}, paths)
				require.NotZero(t, w.FrozenInputs)
			case store_pebble.StageRelations, store_pebble.StageContracts, store_pebble.StageDerived, store_pebble.StageSearch:
				// JSON parse inputs are deferred for linking; module and
				// workspace rows read the independently checked manifests.
				require.NotNil(t, w.Relations)
				require.True(t, w.Relations.IsolationChecked)
				require.Equal(t, []string{"json"}, w.Relations.DeferredLanguages)
				require.NoError(t, s.RequireRelationCoverageContext(ctx, []string{"go"}, []string{"probe.go"}))
				var partial *store_pebble.ErrLinksNotAvailable
				require.ErrorAs(t, s.RequireRelationCoverageContext(ctx, []string{"json"}, nil), &partial)
				require.Equal(t, []string{"json"}, partial.Languages)
			}
			require.NoError(t, s.ReadError())
		}
	})

	t.Run("reopened", func(t *testing.T) {
		head, dir := buildP1StorageModulesHead(t, nil)
		require.NoError(t, head.Close())
		head, err := store_pebble.OpenHead(dir, p1StorageModulesIncarnation, store_pebble.FullProfile)
		require.NoError(t, err)
		defer func() { require.NoError(t, head.Close()) }()
		s := head.OpenSnapshot()
		defer func() { require.NoError(t, s.Close()) }()
		require.NoError(t, s.RequireStage(store_pebble.StageSearch))

		// Literal expectations from the stamped fixture bytes, not either
		// module/workspace emitter: require line 3 and one workspace member.
		wantModule := &graph.Edge{
			From: "go.mod", To: "module::go:example.org/p1-leaf@v1.2.3", Kind: graph.EdgeDependsOnModule,
			FilePath: "go.mod", Line: 3, Origin: graph.OriginASTResolved,
		}
		wantMember := &graph.Edge{
			From: "pkgws::npm:.", To: "packages/member/package.json", Kind: graph.EdgePackageWorkspaceMember,
			FilePath: "package.json", Line: 0, Origin: graph.OriginASTResolved,
			Meta: map[string]any{"ecosystem": "npm", "member_dir": "packages/member"},
		}
		for _, want := range []*graph.Edge{wantModule, wantMember} {
			var all []*graph.Edge
			for e := range s.EdgesByKind(want.Kind) {
				all = append(all, e)
			}
			require.Equal(t, []*graph.Edge{want}, all, "complete %s family", want.Kind)
			require.Contains(t, s.GetOutEdges(want.From), want)
			require.Contains(t, s.GetInEdges(want.To), want)
		}
		require.Equal(t, &graph.Node{
			ID: wantModule.To, Kind: graph.KindModule, Name: "p1-leaf", FilePath: "go.mod", Language: "go",
			Meta: map[string]any{"ecosystem": "go", "path": "example.org/p1-leaf", "version": "v1.2.3", "indirect": false},
		}, s.GetNode(wantModule.To))
		require.Equal(t, &graph.Node{
			ID: wantMember.From, Kind: graph.KindPackage, Name: "workspace:npm", FilePath: "package.json", Language: "json",
			Meta: map[string]any{"package_workspace": true, "ecosystem": "npm", "manifest": "package.json", "member_count": 1},
		}, s.GetNode(wantMember.From))

		const excludedModule = "module::go:example.org/p1-excluded@v0.1.0"
		require.Nil(t, s.GetNode(excludedModule), "exclude is not a dependency")
		require.Empty(t, s.GetInEdges(excludedModule), "no edge to excluded module")
		const otherManifest = "packages/other/package.json"
		other := s.GetNode(otherManifest)
		require.NotNil(t, other, "unlisted workspace candidate is an admitted file")
		require.Equal(t, graph.KindFile, other.Kind)
		for _, e := range s.GetInEdges(otherManifest) {
			require.NotEqual(t, graph.EdgePackageWorkspaceMember, e.Kind, "unlisted package is not a workspace member")
		}
		require.NoError(t, s.ReadError())
	})
}
