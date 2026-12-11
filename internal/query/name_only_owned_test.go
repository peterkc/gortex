package query

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestAttachOwnedNameOnlyCandidatesCheckedTS(t *testing.T) {
	const owner, path = "repo", "repo/src/main.ts"
	seed := &graph.Node{ID: "repo/src/main.ts::Pick", Name: "Pick", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, Language: "typescript"}
	source := &graph.Node{ID: "repo/src/main.ts::caller", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, Language: "typescript"}
	tail := &graph.Node{ID: "repo/src/main.ts::tail", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, Language: "typescript"}
	testOwner := &graph.Node{ID: "repo/src/main.ts::annotated", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, Language: "typescript", Meta: map[string]any{"is_test": true}}
	testChild := &graph.Node{ID: testOwner.ID + "#callback", FilePath: path, RepoPrefix: owner, Kind: graph.KindClosure, Language: "typescript"}
	decoy := &graph.Node{ID: "repo/nested/decoy.ts::Pick", Name: "Pick", FilePath: "repo/nested/decoy.ts", RepoPrefix: "repo/nested", Kind: graph.KindFunction, Language: "typescript"}
	edges := []*graph.Edge{
		{From: source.ID, To: "unresolved::Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 10, Origin: graph.OriginASTInferred, Meta: map[string]any{"callee_expr": "Pick"}},
		{From: source.ID, To: "unresolved::*.Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 10, Origin: graph.OriginASTResolved},
		{From: source.ID, To: "repo::unresolved::Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 10},
		{From: source.ID, To: "repo::unresolved::*.Pick", Kind: graph.EdgeReferences, FilePath: path, Line: 10},
		{From: tail.ID, To: "unresolved::*.Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 11},
		{From: source.ID, To: "unresolved::Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 12},
		{From: source.ID, To: seed.ID, Kind: graph.EdgeCalls, FilePath: path, Line: 12, Origin: graph.OriginASTResolved},
		{From: source.ID, To: "repo::unresolved::*.Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 12, Origin: graph.OriginASTInferred},
		// A real binding at the same site is not in the visible reply. The
		// withheld alias stays a candidate, not a binding to Pick or its decoy.
		{From: source.ID, To: "unresolved::Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 13},
		{From: source.ID, To: decoy.ID, Kind: graph.EdgeCalls, FilePath: path, Line: 13},
		{From: source.ID, To: "unresolved::extern::./elsewhere::Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 14},
		{From: testChild.ID, To: "unresolved::Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 15},
	}
	outside := &graph.Edge{From: decoy.ID, To: "unresolved::Pick", Kind: graph.EdgeCalls, FilePath: decoy.FilePath, Line: 16}
	nodes := []*graph.Node{seed, source, tail, testOwner, testChild, decoy}
	snap := checkedNameOnlyFixture(t, []store_pebble.ParseFacts{
		{File: graph.FileMetaRow{FilePath: path, Size: 1, NodeCount: 5}, EffectiveLanguage: "typescript", Nodes: nodes[:5], Edges: edges},
		{File: graph.FileMetaRow{FilePath: decoy.FilePath, Size: 1, NodeCount: 1}, EffectiveLanguage: "typescript", Nodes: nodes[5:], Edges: []*graph.Edge{outside}},
	})
	native := graph.New()
	native.AddBatch(nodes, append(slices.Clone(edges), outside))
	opts := QueryOptions{RepoAllow: map[string]bool{owner: true}, ExcludeTests: true}
	admit := func(n *graph.Node) bool { return opts.ScopeAllows(n) && !graph.NodeIsTest(snap, n) }
	for _, include := range []bool{false, true} {
		t.Run(fmt.Sprintf("include=%t", include), func(t *testing.T) {
			got := SubGraph{Nodes: []*graph.Node{seed, source}, Edges: []*graph.Edge{edges[6]}, TotalNodes: 2, TotalEdges: 1}
			want := got
			want.AttachNameOnlyCandidates(NewEngine(native).FindNameOnlyCandidates(seed, want.Edges, opts), include)
			require.NoError(t, AttachOwnedNameOnlyCandidates(t.Context(), snap, owner, seed, &got, include, admit))
			require.Equal(t, want, got)
			require.Equal(t, 4, got.NameOnlyCandidates)
			if !include {
				require.Equal(t, []*graph.Edge{edges[6]}, got.Edges)
				return
			}
			require.Len(t, got.Edges, 5)
			require.Equal(t, []*graph.Node{seed, source, tail}, got.Nodes)
			for i, want := range []struct {
				from       string
				line       int
				kind       graph.EdgeKind
				unresolved string
			}{
				{source.ID, 10, graph.EdgeCalls, "unresolved::Pick"},
				{source.ID, 10, graph.EdgeReferences, "repo::unresolved::*.Pick"},
				{tail.ID, 11, graph.EdgeCalls, "unresolved::*.Pick"},
				{source.ID, 13, graph.EdgeCalls, "unresolved::Pick"},
			} {
				row := got.Edges[1+i]
				require.Equal(t, want.from, row.From)
				require.Equal(t, seed.ID, row.To)
				require.Equal(t, want.line, row.Line)
				require.Equal(t, want.kind, row.Kind)
				require.Equal(t, graph.OriginTextMatched, row.Origin)
				require.True(t, row.NameOnly)
				require.Equal(t, want.unresolved, row.Meta["unresolved_target"])
			}
			require.Contains(t, snap.GetInEdges(edges[0].To), edges[0], "projection must not mutate the saved edge")
		})
	}
}

func TestAttachOwnedNameOnlyCandidatesBound(t *testing.T) {
	const owner, path = "repo", "src/a.ts"
	seed := &graph.Node{ID: "seed", Name: "Pick", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction}
	source := &graph.Node{ID: "source", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction}
	other := &graph.Node{ID: "other", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction}
	const repeats, candidates = 4096, 2049
	bound := make([]*graph.Edge, 0, repeats)
	for i := range repeats {
		bound = append(bound, &graph.Edge{From: source.ID, To: seed.ID, FilePath: path, Kind: graph.EdgeCalls, Line: candidates + 1 + i})
	}
	all := slices.Clone(bound)
	for i := candidates; i >= 1; i-- {
		to := "unresolved::Pick"
		if i%2 == 1 {
			to = "unresolved::*.Pick"
		}
		all = append(all, &graph.Edge{From: source.ID, To: to, FilePath: path, Kind: graph.EdgeCalls, Line: i})
	}
	build, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, build.Close()) })
	build.AddBatch([]*graph.Node{seed, source, other}, all)
	require.NoError(t, build.Publish(t.Context()))
	snap, err := build.OpenSnapshot()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	base := SubGraph{Nodes: []*graph.Node{seed, source, other}, Edges: bound, TotalNodes: 3, TotalEdges: repeats, Truncated: true}
	admit := func(*graph.Node) bool { return true }
	hidden := base
	require.NoError(t, AttachOwnedNameOnlyCandidates(t.Context(), snap, owner, seed, &hidden, false, admit))
	require.Equal(t, candidates, hidden.NameOnlyCandidates)
	hidden.NameOnlyCandidates = 0
	require.Equal(t, base, hidden)

	got := base
	require.NoError(t, AttachOwnedNameOnlyCandidates(t.Context(), snap, owner, seed, &got, true, admit))
	require.Equal(t, candidates, got.NameOnlyCandidates)
	require.Equal(t, base.Nodes, got.Nodes)
	require.Equal(t, 3, got.TotalNodes)
	require.True(t, got.Truncated)
	require.Len(t, got.Edges, repeats+200)
	require.Equal(t, repeats+200, got.TotalEdges)
	require.Equal(t, bound, got.Edges[:repeats])
	for i, e := range got.Edges[repeats:] {
		require.True(t, e.NameOnly)
		require.Equal(t, i+1, e.Line)
		require.Equal(t, source.ID, e.From)
		require.Equal(t, seed.ID, e.To)
	}
}

type ownedPlaceholderScanFunc func(func(*graph.Edge, *graph.Node, bool) error) error

func (scan ownedPlaceholderScanFunc) VisitOwnedPlaceholderSites(_ context.Context, _ string, _ []string, visit func(*graph.Edge, *graph.Node, bool) error) error {
	return scan(visit)
}

func TestAttachOwnedNameOnlyCandidatesFailureLeavesReplyUntouched(t *testing.T) {
	const owner, path = "repo", "src/a.ts"
	seed := graph.Node{ID: "seed", Name: "Pick", FilePath: path, RepoPrefix: owner}
	source := graph.Node{ID: "source", FilePath: path, RepoPrefix: owner}
	bound := graph.Edge{From: source.ID, To: seed.ID, Kind: graph.EdgeCalls, FilePath: path, Line: 10}
	candidate := graph.Node{ID: "candidate", FilePath: path, RepoPrefix: owner}
	unbound := &graph.Edge{From: candidate.ID, To: "unresolved::Pick", Kind: graph.EdgeCalls, FilePath: path, Line: 20}
	atBound := bound
	atBound.To = unbound.To
	readErr := errors.New("placeholder read failed")
	for _, tc := range []struct {
		name string
		want error
	}{
		{"read_error_after_candidate", readErr},
		{"cancelled_while_checking_bound_site", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			seedCopy, sourceCopy, boundCopy := seed, source, bound
			got := SubGraph{Nodes: []*graph.Node{&seedCopy, &sourceCopy}, Edges: []*graph.Edge{&boundCopy},
				TotalNodes: 2, TotalEdges: 1, NameOnlyCandidates: 7, Truncated: true}
			want := SubGraph{Nodes: []*graph.Node{&seed, &source}, Edges: []*graph.Edge{&bound},
				TotalNodes: 2, TotalEdges: 1, NameOnlyCandidates: 7, Truncated: true}
			reader := ownedPlaceholderScanFunc(func(visit func(*graph.Edge, *graph.Node, bool) error) error {
				require.NoError(t, visit(unbound, &candidate, false))
				if tc.want == readErr {
					return readErr
				}
				// Return only the callback error, so a reader's own check
				// for cancellation cannot mask a missed query-side check.
				return visit(&atBound, &source, true)
			})
			err := AttachOwnedNameOnlyCandidates(ctx, reader, owner, &seedCopy, &got, true, func(n *graph.Node) bool {
				if n.ID == source.ID {
					cancel()
				}
				return true
			})
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, want, got)
		})
	}
}

func checkedNameOnlyFixture(t *testing.T, facts []store_pebble.ParseFacts) *store_pebble.Snapshot {
	t.Helper()
	const incarnation = "0198abcd-0123-7abc-8def-0123456789ab"
	const profile = store_pebble.FullProfile
	ctx := t.Context()
	build, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, build.Close()) })
	head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), incarnation, profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	var files []store_pebble.ManifestFile
	for _, f := range facts {
		files = append(files, store_pebble.ManifestFile{Path: f.File.FilePath, Language: f.EffectiveLanguage, Size: int64(f.File.Size), Kind: 'f', Content: store_pebble.HeadDigest{3}, Extractor: store_pebble.HeadDigest{4}})
		require.NoError(t, build.AddParsedFile(f.Nodes[0].RepoPrefix, f))
	}
	w := store_pebble.Witness{Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Profile: profile, Stage: store_pebble.StageManifest}
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), files, w, incarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	fileGraph, err := build.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, incarnation)
	require.NoError(t, err)
	base, err := build.RetainFileGraph(ctx, fileGraph)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, fileGraph)
	require.NoError(t, err)
	require.NoError(t, build.CheckRebuildIsolationCoverage(nil))
	relations, err := build.PrepareRelations(ctx, t.TempDir(), base, func(string) string { return "typescript" })
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	snap := head.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	witness, err := snap.Publication()
	require.NoError(t, err)
	require.NoError(t, witness.RequireRelationCoverage([]string{"typescript"}))
	return snap
}
