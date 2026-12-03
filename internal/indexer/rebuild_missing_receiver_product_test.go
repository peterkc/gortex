package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/merkle"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

type missingReceiverProductCase struct {
	Files         map[string]string `json:"files"`
	MethodPath    string            `json:"method_path"`
	OldOwner      string            `json:"old_owner"`
	ExpectedOwner string            `json:"expected_owner"`
	OwnerNode     bool              `json:"owner_node"`
	Methods       int               `json:"methods"`
}

// Baseline witness only. Run separately from the desired-behavior test.
func TestRebuildMissingReceiverProductBaseline(t *testing.T) {
	for _, name := range []string{"go-missing", "go-ambiguous"} {
		t.Run(name, func(t *testing.T) {
			tc, snap, _, err := buildMissingReceiverProduct(t, name)
			require.ErrorIs(t, err, store_pebble.ErrRelationsSeal)
			require.ErrorContains(t, err, fmt.Sprintf("dangling relations endpoint %q", tc.OldOwner))
			var pending *store_pebble.ErrStagePending
			require.ErrorAs(t, snap.RequireStage(store_pebble.StageRelations), &pending)
			require.Equal(t, store_pebble.StageFileGraph, pending.Published)
			t.Logf("Product refusal: case=%s stage=%s endpoint=%q error=%v", name, pending.Published, tc.OldOwner, err)
		})
	}
}

func TestRebuildMissingReceiverProductControls(t *testing.T) {
	for _, name := range []string{"go-present", "go-rekey"} {
		t.Run(name, func(t *testing.T) {
			tc, snap, raw, err := buildMissingReceiverProduct(t, name)
			require.NoError(t, err, "receiver control must publish Relations")
			assertMissingReceiverProductRelations(t, tc, snap, raw)
		})
	}
}

func TestRebuildMissingReceiverProductRetainsOwnerEdge(t *testing.T) {
	for _, name := range []string{"go-missing", "go-ambiguous"} {
		t.Run(name, func(t *testing.T) {
			tc, snap, raw, err := buildMissingReceiverProduct(t, name)
			require.NoError(t, err, "Relations must seal without inventing or rebinding the missing Go receiver")
			assertMissingReceiverProductRelations(t, tc, snap, raw)
		})
	}
}

func buildMissingReceiverProduct(t *testing.T, name string) (missingReceiverProductCase, *store_pebble.Snapshot, map[string]*graph.Edge, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("checkout rebuild worker is unsupported on Windows")
	}
	data, err := os.ReadFile("testdata/w3-missing-receiver/fixture-spec.json")
	require.NoError(t, err)
	var cases map[string]missingReceiverProductCase
	require.NoError(t, json.Unmarshal(data, &cases))
	require.Contains(t, cases, name)
	tc := cases[name]
	require.Contains(t, tc.Files, tc.MethodPath)
	require.Positive(t, tc.Methods)
	root, src := rebuildInputFixture(t)
	for file, content := range tc.Files {
		path := filepath.Join(root, filepath.FromSlash(file))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}

	cfg := config.Default().Index
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}},
		Bounds:  rebuildTransformBounds{CaptureBytes: 64 << 10, FileBytes: 64 << 10},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "")
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "")
	exe, err := os.Executable()
	require.NoError(t, err)
	headDir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stopAtRelations := errors.New("test publisher stops after ingesting Relations")
	var stages []store_pebble.Stage
	buildErr := func() error {
		h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Close()) }()
		return idx.runRebuildCheckout(ctx, src, req, nil, false,
			exe, []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), headDir,
			func(ctx context.Context, offer store_pebble.StageTables) error {
				if _, err := h.PublishStage(ctx, offer); err != nil {
					return err
				}
				stages = append(stages, offer.Witness.Stage)
				// Do not ACK Relations: this test owns no downstream stage.
				if offer.Witness.Stage == store_pebble.StageRelations {
					return stopAtRelations
				}
				return nil
			})
	}()
	wantStages := []store_pebble.Stage{store_pebble.StageManifest, store_pebble.StageFileGraph}
	if errors.Is(buildErr, stopAtRelations) {
		wantStages = append(wantStages, store_pebble.StageRelations)
		buildErr = nil // local publisher stop, only possible after real Relations ingest
	}
	require.Equal(t, wantStages, stages, "unexpected published prefix: %v", buildErr)

	h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	snap := h.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	pub, err := snap.Publication()
	require.NoError(t, err)
	require.Equal(t, wantStages[len(wantStages)-1], pub.Stage)
	raw := readMissingReceiverProductReceipt(t, snap, req, tc)
	for id := range raw {
		n := snap.GetNode(id)
		require.NotNil(t, n, id)
		require.Equal(t, graph.KindMethod, n.Kind, id)
		require.Equal(t, tc.MethodPath, n.FilePath, id)
	}
	if tc.OldOwner != tc.ExpectedOwner || !tc.OwnerNode {
		require.Nil(t, snap.GetNode(tc.OldOwner), "no synthetic receiver node")
	}
	if name == "go-ambiguous" {
		for _, id := range []string{"type_a.go::MethodOwner", "type_b.go::MethodOwner"} {
			n := snap.GetNode(id)
			require.NotNil(t, n, id)
			require.Equal(t, graph.KindType, n.Kind, id)
		}
	}
	require.NoError(t, snap.ReadError())
	t.Logf("Product checkout: case=%s stages=%v raw_member_of=%d raw_owner=%q", name, stages, len(raw), tc.OldOwner)
	return tc, snap, raw, buildErr
}

func readMissingReceiverProductReceipt(t *testing.T, snap *store_pebble.Snapshot, req rebuildBuildRequest, tc missingReceiverProductCase) map[string]*graph.Edge {
	t.Helper()
	// FileGraph publishes declarations, not raw relations. Read the actual
	// worker's immutable parse receipt at the key named by that manifest.
	var manifest store_pebble.ManifestFile
	require.NoError(t, snap.ManifestFiles(t.Context(), func(file store_pebble.ManifestFile) error {
		if file.Path == tc.MethodPath {
			manifest = file
		}
		return nil
	}))
	require.Equal(t, tc.MethodPath, manifest.Path)
	require.Equal(t, "go", manifest.Language)
	in := rebuildInput{Path: manifest.Path, Language: manifest.Language, Kind: merkle.FileKind(manifest.Kind), Content: rebuildDigest(manifest.Content)}
	store := rebuildParseStore{dir: req.ParseDir, limit: req.ParseLimit}
	payload, err := store.read(in.parseKey(rebuildDigest(manifest.Extractor)))
	require.NoError(t, err)
	base, _, _, err := store_pebble.DecodeContractParseFacts(payload)
	require.NoError(t, err)
	require.Equal(t, tc.MethodPath, base.File.FilePath)
	require.Equal(t, "go", base.EffectiveLanguage)

	methods := make(map[string]struct{})
	for _, n := range base.Nodes {
		if n.Kind == graph.KindMethod && n.FilePath == tc.MethodPath {
			methods[n.ID] = struct{}{}
		}
	}
	require.Len(t, methods, tc.Methods)
	raw := make(map[string]*graph.Edge)
	var hasPendingCall bool
	for _, edge := range base.Edges {
		if edge.Kind == graph.EdgeCalls && graph.IsUnresolvedTarget(edge.To) {
			hasPendingCall = true
		}
		if _, method := methods[edge.From]; !method || edge.Kind != graph.EdgeMemberOf {
			continue // P1 also has field membership, outside this assertion.
		}
		require.Equal(t, tc.OldOwner, edge.To)
		require.Equal(t, tc.MethodPath, edge.FilePath)
		require.NotContains(t, raw, edge.From, "one owner edge per method")
		raw[edge.From] = edge
	}
	require.Len(t, raw, tc.Methods)
	require.True(t, hasPendingCall, "real pending call input activates Go receiver rebind")
	return raw
}

func assertMissingReceiverProductRelations(t *testing.T, tc missingReceiverProductCase, snap *store_pebble.Snapshot, raw map[string]*graph.Edge) {
	t.Helper()
	require.NoError(t, snap.RequireStage(store_pebble.StageRelations))
	if tc.OwnerNode {
		n := snap.GetNode(tc.ExpectedOwner)
		require.NotNil(t, n, tc.ExpectedOwner)
		require.Equal(t, graph.KindType, n.Kind)
	} else {
		require.Nil(t, snap.GetNode(tc.ExpectedOwner), "missing receiver must stay absent")
	}
	var want []*graph.Edge
	for method, edge := range raw {
		expected := *edge
		expected.To = tc.ExpectedOwner // rekey changes only the target
		want = append(want, &expected)
		require.Equal(t, []*graph.Edge{&expected}, missingReceiverProductMemberEdges(snap.GetOutEdges(method)), method)
	}
	require.ElementsMatch(t, want, missingReceiverProductMemberEdges(snap.GetInEdges(tc.ExpectedOwner)))
	var byKind []*graph.Edge
	for edge := range snap.EdgesByKind(graph.EdgeMemberOf) {
		if _, method := raw[edge.From]; method {
			byKind = append(byKind, edge)
		}
	}
	require.ElementsMatch(t, want, byKind)
	if tc.ExpectedOwner != tc.OldOwner {
		require.Empty(t, missingReceiverProductMemberEdges(snap.GetInEdges(tc.OldOwner)), "no stale incoming edge after rekey")
	}
	require.NoError(t, snap.ReadError())
}

func missingReceiverProductMemberEdges(edges []*graph.Edge) []*graph.Edge {
	var members []*graph.Edge
	for _, e := range edges {
		if e.Kind == graph.EdgeMemberOf {
			members = append(members, e)
		}
	}
	return members
}
