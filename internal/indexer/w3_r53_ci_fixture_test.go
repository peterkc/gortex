// Disposable R53 SMALL FIXTURE. No D26/corpus or VM evidence credit.
package indexer

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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

// These are real accepted source bytes, not prebuilt graph rows or fake receipts.
const r53SmallSource = `package small
import "os"
func RehearsalCaller() {
	RehearsalCallee()
	_ = os.Getenv("R53FIXTURETOKEN")
}
func RehearsalCallee() {}
`
const r53SmallCaller = "sample.go::RehearsalCaller"
const r53SmallCallee = "sample.go::RehearsalCallee"
const r53SmallContract = "env::R53FIXTURETOKEN"

func TestR53SmallFixtureWholeSequence(t *testing.T) {
	root, src := rebuildInputFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.org/r53fixture\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "sample.go"), []byte(r53SmallSource), 0600))
	cfg := config.Default().Index
	cfg.Workers = 2
	cfg.SkipUntrackedAssets = false
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	// Real native SQLite path, before enabling Product observer hooks.
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
	t.Setenv("GORTEX_SHADOW_MAX_BYTES", "1073741824")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	native := newFTSStore(t)
	nativeIdx := New(native, reg, cfg, zap.NewNop())
	t.Cleanup(nativeIdx.Close)
	require.NoError(t, nativeIdx.checkRebuildProvidersOff())
	_, err := nativeIdx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	check := func(s interface {
		GetNode(string) *graph.Node
		GetOutEdges(string) []*graph.Edge
		GetInEdges(string) []*graph.Edge
	}) {
		t.Helper()
		require.NotNil(t, s.GetNode(r53SmallCaller))
		require.NotNil(t, s.GetNode(r53SmallCallee))
		require.True(t, slices.ContainsFunc(s.GetOutEdges(r53SmallCaller), func(e *graph.Edge) bool {
			return e.Kind == graph.EdgeCalls && e.To == r53SmallCallee
		}))
		require.False(t, slices.ContainsFunc(s.GetOutEdges(r53SmallCallee), func(e *graph.Edge) bool {
			return e.Kind == graph.EdgeCalls && e.To == r53SmallCaller
		}))
		n := s.GetNode(r53SmallContract)
		require.NotNil(t, n)
		require.Equal(t, graph.KindContract, n.Kind)
		require.Equal(t, "sample.go", n.FilePath)
		require.Equal(t, r53SmallCaller, n.Meta["symbol_id"])
		require.Nil(t, s.GetNode("env::R53ABSENTTOKEN"))
		owners := s.GetInEdges(r53SmallContract)
		require.Len(t, owners, 1)
		require.Equal(t, graph.EdgeConsumes, owners[0].Kind)
		require.Equal(t, r53SmallCaller, owners[0].From)
	}
	check(native)
	// Distinct fixture identity: never the supported D26 corpus or driver.
	out, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	out = filepath.Join(out, "PRODUCT")
	require.NoError(t, os.Mkdir(out, 0700))
	t.Setenv("W3_OUT", out)
	t.Setenv("W3_CORPUS", "r53-small-fixture")
	t.Setenv("W3_SCOPE", "supported")
	t.Setenv("W3_SPILL_BYTES", "1048576")
	t.Setenv("W3_PRODUCT_CHILD", "")
	t.Setenv("R53_SMALL_FIXTURE_CHILD", "1")
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	require.NoError(t, idx.checkRebuildProvidersOff())
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}},
		Bounds: rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	headDir := filepath.Join(t.TempDir(), "head")
	h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var stages []store_pebble.Stage
	var pinned *store_pebble.Snapshot
	err = idx.runRebuildCheckout(ctx, src, req, nil, false, exe, []string{"-test.run=^TestR53SmallFixtureChild$", "--"}, t.TempDir(), headDir,
		func(ctx context.Context, offer store_pebble.StageTables) error {
			stages = append(stages, offer.Witness.Stage)
			if _, err := h.PublishStage(ctx, offer); err != nil {
				return err
			}
			s := h.OpenSnapshot()
			defer func() { require.NoError(t, s.Close()) }()
			w, err := s.Publication()
			if err != nil {
				return err
			}
			require.Equal(t, offer.Witness.Stage, w.Stage)
			if w.Stage == store_pebble.StageRelations {
				pinned = h.OpenSnapshot()
				t.Cleanup(func() { require.NoError(t, pinned.Close()) })
				var pending *store_pebble.ErrStagePending
				require.ErrorAs(t, pinned.RequireStage(store_pebble.StageContracts), &pending)
				require.Nil(t, pinned.GetNode(r53SmallContract))
				require.NoError(t, s.RequireRelationCoverageContext(ctx, []string{"go"}, []string{"sample.go"}))
			}
			if w.Stage == store_pebble.StageContracts || w.Stage == store_pebble.StageDerived || w.Stage == store_pebble.StageSearch {
				require.Equal(t, &store_pebble.ContractCoverage{}, w.Contracts)
				check(s)
			}
			if w.Stage == store_pebble.StageRelations || w.Stage == store_pebble.StageContracts || w.Stage == store_pebble.StageSearch {
				tag := "published-" + w.Stage.String()
				if w.Stage == store_pebble.StageSearch {
					tag = "publication"
				}
				if err := s.W3ProductPublished(ctx, tag); err != nil {
					return err
				}
				return store_pebble.W3ProductRows(tag+"-witness.ndjson", false, func(enc *json.Encoder) error { return enc.Encode(w) })
			}
			return s.ReadError()
		})
	require.NoError(t, err)
	all := store_pebble.CoreStages()
	require.Equal(t, all[:], stages)
	require.NotNil(t, pinned)
	var pending *store_pebble.ErrStagePending
	require.ErrorAs(t, pinned.RequireStage(store_pebble.StageContracts), &pending)
	require.Nil(t, pinned.GetNode(r53SmallContract))
	s := h.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.RequireStage(store_pebble.StageSearch))
	hits, err := s.SearchSymbols("r53fixturetoken r53fixturetoken", 20)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(hits, func(hit graph.SymbolHit) bool { return hit.NodeID == r53SmallContract && hit.Score > 0 }))
	hits, err = s.SearchSymbols("r53absenttoken r53absenttoken", 20)
	require.NoError(t, err)
	require.Empty(t, hits)
	// The consumer must run on these exact producer streams, in the same job.
	// It is a second Go package, not a source/VM qualification or fake codec.
	cmd := exec.CommandContext(t.Context(), "go", "test", "-mod=readonly", "-p=2", "-count=1", "-timeout=5m", "-v", "-run=^TestR53SmallFixtureC3Handoff$", "./internal/graph/store_pebble")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "R53_SMALL_FIXTURE_RECEIPTS="+out)
	output, err := cmd.CombinedOutput()
	t.Logf("%s", output)
	require.NoError(t, err)
	require.Contains(t, string(output), "R53_SMALL_FIXTURE_C3_HANDOFF PASS")
}

func TestR53SmallFixtureChild(t *testing.T) {
	if os.Getenv("R53_SMALL_FIXTURE_CHILD") != "1" {
		t.Skip("isolated small fixture worker only")
	}
	t.Setenv("W3_PRODUCT_CHILD", "1")
	TestW3ProductProjectionChild(t)
}
