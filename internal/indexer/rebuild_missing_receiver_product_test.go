package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/merkle"
	"github.com/zzet/gortex/internal/indexer/source"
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

func TestRebuildMissingReceiverProductControls(t *testing.T) {
	for _, name := range []string{"go-present", "go-rekey"} {
		t.Run(name, func(t *testing.T) {
			tc, _, src := missingReceiverProductFixture(t, name)
			buildMissingReceiverProduct(t, name, tc, src, t.TempDir(), store_pebble.FullProfile)
		})
	}
}

func TestRebuildMissingReceiverProductRetainsOwnerEdge(t *testing.T) {
	for _, name := range []string{"go-missing", "go-ambiguous", "go-cross-dir", "go-no-pending"} {
		t.Run(name, func(t *testing.T) {
			tc, _, src := missingReceiverProductFixture(t, name)
			full := buildMissingReceiverProduct(t, name, tc, src, t.TempDir(), store_pebble.FullProfile)
			if name != "go-missing" {
				return
			}
			projected := buildMissingReceiverProduct(t, name, tc, src, t.TempDir(), store_pebble.DefaultProfile)
			local := tc.OldOwner + ".applyLap#local:laps@+2"
			require.NotNil(t, full.GetNode(local))
			require.Nil(t, projected.GetNode(local))
			require.Empty(t, projected.GetOutEdges(local))
			methodCall := func(e *graph.Edge) bool {
				return e.FilePath == tc.MethodPath && strings.HasPrefix(e.From, tc.OldOwner+".")
			}
			wantCalls := missingReceiverProductEdges(full.EdgesByKind(graph.EdgeCalls), methodCall)
			require.NotEmpty(t, wantCalls)
			gotCalls := missingReceiverProductEdges(projected.EdgesByKind(graph.EdgeCalls), methodCall)
			require.ElementsMatch(t, wantCalls, gotCalls, "projecting locals must not change the P1 method Calls")
			require.NoError(t, full.ReadError())
			require.NoError(t, projected.ReadError())
		})
	}
}

func TestRebuildMissingReceiverProductRemoveAndReadd(t *testing.T) {
	const name = "go-rekey"
	const declaringFile = "types.go"
	tc, root, src := missingReceiverProductFixture(t, name)
	cache := t.TempDir()
	first := buildMissingReceiverProduct(t, name, tc, src, cache, store_pebble.FullProfile)

	// Each frozen checkout epoch has its own head. Reuse the same parse
	// cache and checkout, not the older epoch's staged publication.
	path := filepath.Join(root, declaringFile)
	require.NoError(t, os.Remove(path))
	removed := tc
	removed.ExpectedOwner, removed.OwnerNode = tc.OldOwner, false
	without := buildMissingReceiverProduct(t, name, removed, src, cache, store_pebble.FullProfile)
	require.Empty(t, without.GetFileNodes(declaringFile))
	require.Nil(t, without.GetNode(tc.ExpectedOwner))
	require.Empty(t, without.GetInEdges(tc.ExpectedOwner), "no incoming key to the removed declaration")
	stale, complete, err := without.GetInEdgesByNodeIDsFromRepos([]string{tc.ExpectedOwner}, []string{""})
	require.NoError(t, err)
	require.True(t, complete)
	require.Empty(t, stale)
	require.Less(t, without.EdgeCount(), first.EdgeCount())

	require.Contains(t, tc.Files, declaringFile)
	require.NoError(t, os.WriteFile(path, []byte(tc.Files[declaringFile]), 0o600))
	restored := buildMissingReceiverProduct(t, name, tc, src, cache, store_pebble.FullProfile)
	cold := buildMissingReceiverProduct(t, name, tc, src, t.TempDir(), store_pebble.FullProfile)
	before, after := first.AllEdges(), restored.AllEdges()
	require.ElementsMatch(t, before, after, "remove/re-add must restore the exact mini-fixture rows and count")
	require.ElementsMatch(t, cold.AllEdges(), after, "cached and cold same-profile Relations")
	unrelated := func(e *graph.Edge) bool { return e.FilePath == tc.MethodPath && e.Kind != graph.EdgeMemberOf }
	want := missingReceiverProductEdges(slices.Values(before), unrelated)
	require.NotEmpty(t, missingReceiverProductEdges(slices.Values(want), func(e *graph.Edge) bool { return e.Kind == graph.EdgeCalls }))
	require.ElementsMatch(t, want, missingReceiverProductEdges(slices.Values(without.AllEdges()), unrelated))
	for _, snap := range []*store_pebble.Snapshot{first, without, restored, cold} {
		require.NoError(t, snap.ReadError())
	}
}

func missingReceiverProductFixture(t *testing.T, name string) (missingReceiverProductCase, string, *source.FilesystemSource) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("checkout rebuild worker is unsupported on Windows (D124)")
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
	return tc, root, src
}

func buildMissingReceiverProduct(t *testing.T, name string, tc missingReceiverProductCase, src *source.FilesystemSource, parseDir string, profile store_pebble.Profile) *store_pebble.Snapshot {
	t.Helper()
	root := src.FrozenRoot().Name()
	cfg := config.Default().Index
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	req := rebuildBuildRequest{
		Root: root, ParseDir: parseDir, ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}},
		Bounds:  rebuildTransformBounds{CaptureBytes: 64 << 10, FileBytes: 64 << 10},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: profile, Stage: store_pebble.StageManifest},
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
	require.ErrorIs(t, buildErr, stopAtRelations, "Relations must seal and publish")
	require.Equal(t, []store_pebble.Stage{store_pebble.StageManifest, store_pebble.StageFileGraph, store_pebble.StageRelations}, stages)

	h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	snap := h.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	pub, err := snap.Publication()
	require.NoError(t, err)
	require.Equal(t, store_pebble.StageRelations, pub.Stage)
	require.Equal(t, profile, pub.Profile)
	raw := readMissingReceiverProductReceipt(t, snap, req, tc, name != "go-no-pending")
	for id, edge := range raw {
		n := snap.GetNode(id)
		require.NotNil(t, n, id)
		require.Equal(t, graph.KindMethod, n.Kind, id)
		require.Equal(t, "go", n.Language, id)
		require.Equal(t, tc.MethodPath, n.FilePath, id)
		require.Equal(t, edge.Line, n.StartLine, id)
	}
	if tc.OldOwner != tc.ExpectedOwner || !tc.OwnerNode {
		require.Nil(t, snap.GetNode(tc.OldOwner), "no synthetic receiver node")
	}
	var unbound []string
	switch name {
	case "go-ambiguous":
		unbound = []string{"type_a.go::MethodOwner", "type_b.go::MethodOwner"}
	case "go-cross-dir":
		unbound = []string{"other/types.go::MethodOwner"}
	case "go-no-pending":
		unbound = []string{"types.go::MethodOwner"}
	}
	for _, id := range unbound {
		n := snap.GetNode(id)
		require.NotNil(t, n, id)
		require.Equal(t, graph.KindType, n.Kind, id)
		require.Empty(t, missingReceiverProductMemberEdges(snap.GetInEdges(id)), "candidate must stay unbound: %s", id)
	}
	assertMissingReceiverProductRelations(t, name, tc, snap, raw)
	return snap
}

func readMissingReceiverProductReceipt(t *testing.T, snap *store_pebble.Snapshot, req rebuildBuildRequest, tc missingReceiverProductCase, wantPending bool) map[string]*graph.Edge {
	t.Helper()
	// FileGraph publishes declarations, not raw relations. Read the actual
	// worker's immutable parse receipt at the key named by that manifest.
	read := func(path string) store_pebble.ParseFacts {
		manifest, err := snap.ManifestFile(path)
		require.NoError(t, err)
		require.Equal(t, path, manifest.Path)
		require.Equal(t, "go", manifest.Language)
		in := rebuildInput{Path: manifest.Path, Language: manifest.Language, Kind: merkle.FileKind(manifest.Kind), Content: rebuildDigest(manifest.Content)}
		store := rebuildParseStore{dir: req.ParseDir, limit: req.ParseLimit}
		payload, err := store.read(in.parseKey(rebuildDigest(manifest.Extractor)))
		require.NoError(t, err)
		base, _, _, err := store_pebble.DecodeContractParseFacts(payload)
		require.NoError(t, err)
		require.Equal(t, path, base.File.FilePath)
		require.Equal(t, "go", base.EffectiveLanguage)
		return base
	}
	base := read(tc.MethodPath)
	if !wantPending {
		for path := range tc.Files {
			if path == tc.MethodPath || filepath.Ext(path) != ".go" {
				continue
			}
			for _, edge := range read(path).Edges {
				require.False(t, graph.IsUnresolvedTarget(edge.To), "unexpected pending input from %s: %s", path, edge.To)
			}
		}
	}

	methods := make(map[string]struct{})
	for _, n := range base.Nodes {
		if n.Kind == graph.KindMethod && n.FilePath == tc.MethodPath {
			methods[n.ID] = struct{}{}
		}
	}
	require.Len(t, methods, tc.Methods)
	raw := make(map[string]*graph.Edge)
	var hasPending bool
	for _, edge := range base.Edges {
		if graph.IsUnresolvedTarget(edge.To) && (edge.Kind == graph.EdgeCalls || !wantPending) {
			hasPending = true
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
	require.Equal(t, wantPending, hasPending, "checked method-file receipt pending input")
	return raw
}

func assertMissingReceiverProductRelations(t *testing.T, name string, tc missingReceiverProductCase, snap *store_pebble.Snapshot, raw map[string]*graph.Edge) {
	t.Helper()
	require.NoError(t, snap.RequireStage(store_pebble.StageRelations))
	if tc.OwnerNode {
		n := snap.GetNode(tc.ExpectedOwner)
		require.NotNil(t, n, tc.ExpectedOwner)
		require.Equal(t, graph.KindType, n.Kind)
	} else {
		require.Nil(t, snap.GetNode(tc.ExpectedOwner), "missing receiver must stay absent")
	}
	// Native CI 47020879380 supplied all stored fields of the original four
	// cases. The two new controls use the same parser row at line 3.
	lines := map[string]int{"Touch": 3}
	switch name {
	case "go-missing":
		lines = map[string]int{"startApplyLaps": 20, "applyLap": 25, "finishApplyLaps": 38}
	case "go-present":
		lines["Touch"] = 5
	}
	var want []*graph.Edge
	for method, line := range lines {
		id := tc.OldOwner + "." + method
		edge := &graph.Edge{From: id, To: tc.OldOwner, Kind: graph.EdgeMemberOf, FilePath: tc.MethodPath, Line: line}
		require.Equal(t, edge, raw[id], "checked parser row at the native key")
		published := *edge
		published.To = tc.ExpectedOwner
		want = append(want, &published)
		require.Equal(t, []*graph.Edge{&published}, missingReceiverProductMemberEdges(snap.GetOutEdges(id)), id)
		require.Equal(t, []graph.NodeFanRow{{NodeID: id, FanOut: 1}}, snap.NodeFanCounts([]string{id}, nil, []graph.EdgeKind{graph.EdgeMemberOf}))
		if !tc.OwnerNode {
			walk, ok, err := snap.BFSAdmissionFilteredContext(t.Context(), graph.BFSAdmissionRequest{
				Seed: id, Direction: graph.DirectionForward, Kinds: []graph.EdgeKind{graph.EdgeMemberOf}, Depth: 1, Limit: 8,
			}, graph.OutlineEdgeFilter{})
			require.NoError(t, err)
			require.True(t, ok)
			require.Empty(t, walk.Nodes, "no invented walk neighbor from %s", id)
		}
	}
	require.Len(t, want, tc.Methods)
	require.ElementsMatch(t, want, missingReceiverProductMemberEdges(snap.GetInEdges(tc.ExpectedOwner)))
	var byKind []*graph.Edge
	for edge := range snap.EdgesByKind(graph.EdgeMemberOf) {
		if _, method := raw[edge.From]; method {
			byKind = append(byKind, edge)
		}
	}
	require.ElementsMatch(t, want, byKind)
	owners := []string{tc.ExpectedOwner}
	counts := snap.InEdgeCountsByKind([]graph.EdgeKind{graph.EdgeMemberOf})
	require.Equal(t, tc.Methods, counts[tc.ExpectedOwner])
	if tc.OwnerNode {
		require.Equal(t, []graph.NodeFanRow{{NodeID: tc.ExpectedOwner, FanIn: tc.Methods}},
			snap.NodeFanCounts(owners, []graph.EdgeKind{graph.EdgeMemberOf}, nil))
	}
	if tc.ExpectedOwner != tc.OldOwner {
		owners = append(owners, tc.OldOwner)
		require.Empty(t, missingReceiverProductMemberEdges(snap.GetInEdges(tc.OldOwner)), "no stale incoming edge after rekey")
		require.Zero(t, counts[tc.OldOwner], "no stale kind count after rekey")
	}
	// The checkout uses the empty repo prefix. Its incoming-by-repo reader
	// still exposes the physical keys; RepoStats omits this scope.
	owned, complete, err := snap.GetInEdgesByNodeIDsFromRepos(owners, []string{""})
	require.NoError(t, err)
	require.True(t, complete)
	require.ElementsMatch(t, want, missingReceiverProductMemberEdges(owned[tc.ExpectedOwner]))
	if tc.ExpectedOwner != tc.OldOwner {
		require.Empty(t, missingReceiverProductMemberEdges(owned[tc.OldOwner]))
	}
	foreign, complete, err := snap.GetInEdgesByNodeIDsFromRepos(owners, []string{"foreign"})
	require.NoError(t, err)
	require.True(t, complete)
	require.Empty(t, foreign)
	require.Len(t, snap.AllEdges(), snap.EdgeCount())
	require.NoError(t, snap.ReadError())
}

func missingReceiverProductMemberEdges(edges []*graph.Edge) []*graph.Edge {
	return missingReceiverProductEdges(slices.Values(edges), func(e *graph.Edge) bool { return e.Kind == graph.EdgeMemberOf })
}

func missingReceiverProductEdges(edges iter.Seq[*graph.Edge], keep func(*graph.Edge) bool) []*graph.Edge {
	var out []*graph.Edge
	for e := range edges {
		if keep(e) {
			out = append(out, e)
		}
	}
	return out
}
