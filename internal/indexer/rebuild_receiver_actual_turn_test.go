package indexer

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// This disposable diagnostic compares actual capability-turn inputs from two
// cold builds of one frozen Go fixture. It does not establish same raw receipt
// identity, cross-language corpus equality or stage readiness.
func TestRebuildReceiverActualTurn(t *testing.T) {
	ctx := t.Context()
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	root, src := rebuildInputFixture(t)
	const path = "p/m.go"
	const body = `package p
 type T struct { n int }
 func (s *T) Bump() { s.n = 1 }
 func (s *T) Tick() { s.Bump() }
 func (s *T) Masked() {
    s.n = 2; s.Bump()
    s.Bump()
 }
`
	writeRebuildTSAliasFixtureFile(t, root, "go.mod", "module example.test/receiver\n")
	writeRebuildTSAliasFixtureFile(t, root, path, body)
	cfg := config.Default().Index
	cfg.Workers = 1
	cfg.Languages = []string{"go"}
	off := false
	cfg.Coverage.Modules.Enabled, cfg.Coverage.Clones.Enabled = &off, &off
	logger := zap.NewNop()

	var nativeBefore rebuildReceiverBefore
	var nativeAfter []rebuildReceiverAccess
	nativeCuts := 0
	func() {
		g := graph.New()
		reg := parser.NewRegistry()
		languages.RegisterAll(reg)
		idx := New(g, reg, cfg, logger)
		defer idx.Close()
		require.NoError(t, idx.checkRebuildProvidersOff())
		idx.SetRootPath(root)
		idx.rebuildT192Capability = func(store graph.Store, before bool) error {
			actual, ok := store.(*graph.Graph)
			if !ok || actual != g {
				return fmt.Errorf("T192 native capability expected its original Graph, got %T", store)
			}
			switch {
			case before && nativeCuts == 0:
				rows, err := rebuildReceiverSnapshot(rebuildReceiverNativeSource(actual))
				if err != nil {
					return err
				}
				nativeBefore = rows
			case !before && nativeCuts == 1:
				rows, err := rebuildReceiverAccessRowsAt(rebuildReceiverNativeSource(actual))
				if err != nil {
					return err
				}
				nativeAfter = rows
			default:
				return fmt.Errorf("T192 native capability cut %d repeated or out of order", nativeCuts)
			}
			nativeCuts++
			return nil
		}
		_, err := idx.IndexCtx(ctx, root)
		require.NoError(t, err)
	}()
	require.Equal(t, 2, nativeCuts)
	require.Len(t, nativeBefore.Methods, 3)
	require.Len(t, nativeBefore.Fields, 1)
	require.Len(t, nativeBefore.Writes, 2)
	require.Len(t, nativeBefore.Calls, 3)
	require.Len(t, nativeBefore.Direct, 2)
	require.Empty(t, nativeBefore.Accesses)
	// Full native synthesis emits two direct winners and one surviving
	// indirect winner. The first Masked call has the same identity as its
	// direct write; the later call must not revive the masked claim.
	var nativeDirect []rebuildReceiverAccess
	indirect := 0
	for _, row := range nativeAfter {
		if yes, _ := row.Edge.Meta["indirect"].(bool); yes {
			indirect++
			require.Equal(t, path+"::T.Tick", row.Edge.From)
			continue
		}
		nativeDirect = append(nativeDirect, row)
	}
	require.Len(t, nativeDirect, 2)
	require.Equal(t, 1, indirect)

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	owner := New(graph.New(), reg, cfg, logger)
	defer owner.Close()
	require.NoError(t, owner.checkRebuildProvidersOff())
	owner.SetRootPath(root)
	owner.SetContentSource(src)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: make(map[string]rebuildDigest),
		Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 1024},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{1}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	for _, lang := range reg.SupportedLanguages() {
		req.Recipes[lang] = rebuildDigest(sha256.Sum256([]byte("t192-fixture:" + lang)))
	}
	workerCuts := 0
	var workerBefore rebuildReceiverBefore
	var workerDirect []rebuildReceiverAccess
	require.Nil(t, rebuildT192CapabilityProbe)
	rebuildT192CapabilityProbe = func(view store_pebble.RebuildView, before bool) error {
		switch {
		case before && workerCuts == 0:
			rows, err := rebuildReceiverViewSnapshot(ctx, view)
			if err != nil {
				return err
			}
			workerBefore = rows
		case !before && workerCuts == 1:
			rows, err := rebuildReceiverAccessRowsAt(rebuildReceiverViewSource(ctx, view))
			if err != nil {
				return err
			}
			workerDirect = rows
		default:
			return fmt.Errorf("T192 B2 capability cut %d repeated or out of order", workerCuts)
		}
		workerCuts++
		return nil
	}
	defer func() { rebuildT192CapabilityProbe = nil }()
	gate := owner.newContentAdmissionGate()
	var offered []store_pebble.Stage
	err := withRebuildCheckoutBuildInputs(ctx, t.TempDir(), src, req, owner.excludeMatcher(), false,
		func(key string, mode fs.FileMode, member rebuildGitMember, raw *int64, emit func(rebuildSidecarRow) error) (rebuildCheckoutLeaf, error) {
			return owner.freezeRebuildCheckoutLeaf(ctx, src.FrozenRoot(), key, mode, member, gate, 1024, raw, emit)
		}, func(epoch rebuildCheckoutInputs, raw *int64, emit func(rebuildSidecarRow) error) (string, error) {
			return captureRebuildCheckoutFacts(ctx, src, epoch, true, cfg.Coverage.IsEnabled("modules"), raw, emit)
		}, func(lease string, bound rebuildBuildRequest, inputs []rebuildInput) error {
			require.Len(t, inputs, 1)
			require.Equal(t, path, inputs[0].Path)
			require.NoError(t, writeRebuildBuildRequest(ctx, lease, bound, cfg, inputs))
			return buildRebuildStages(ctx, lease, logger, store_pebble.OpenBuild, rebuildTestLinkOptions(t), func(stage store_pebble.StageTables) error {
				offered = append(offered, stage.Witness.Stage)
				return nil
			})
		})
	require.ErrorIs(t, err, errRebuildBuildIncomplete)
	require.Equal(t, []store_pebble.Stage{store_pebble.StageManifest, store_pebble.StageFileGraph}, offered)
	require.Equal(t, 2, workerCuts)
	require.Equal(t, nativeBefore.Methods, workerBefore.Methods, "eligible methods")
	require.Equal(t, nativeBefore.Fields, workerBefore.Fields, "all field candidates and election")
	require.Equal(t, nativeBefore.Writes, workerBefore.Writes, "own writes")
	require.Equal(t, nativeBefore.Calls, workerBefore.Calls, "typed receiver calls")
	require.Equal(t, nativeBefore.Direct, workerBefore.Direct, "direct access competitors")
	require.Equal(t, nativeBefore.Accesses, workerBefore.Accesses, "preexisting field accesses")
	require.Equal(t, nativeDirect, workerDirect, "actual direct-only winners")
}
