package query

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestFindOwnedUsageNameOnlyCandidatesMatchesNative(t *testing.T) {
	const owner, path = "repo", "repo/src/main.ts"
	const callCount = 270 // More than one replay window and past the row cap.
	seed := &graph.Node{ID: path + "::Pick", Name: "Pick", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, Language: "typescript"}
	caller := &graph.Node{ID: path + "::zCaller", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, Language: "typescript"}
	other := &graph.Node{ID: path + "::aCaller", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, Language: "typescript"}
	denied := &graph.Node{ID: path + "::testCaller", FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, Language: "typescript", Meta: map[string]any{"is_test": true}}
	nodes := []*graph.Node{seed, caller, other, denied}
	const bare, member = "unresolved::Pick", "unresolved::*.Pick"
	primary := &graph.Edge{From: caller.ID, To: seed.ID, FilePath: path, Line: callCount, Kind: graph.EdgeCalls, Meta: map[string]any{"call_sites": []string{path + ":1"}}}
	edges := []*graph.Edge{
		primary,
		// This primary binding is outside the visible bound scan. Its site
		// still counts as a name-only candidate.
		{From: caller.ID, To: seed.ID, FilePath: path, Line: 3, Kind: graph.EdgeCalls},
		// The alternate placeholder has a stronger origin, but Native keeps
		// the bare placeholder representation at this call site.
		{From: caller.ID, To: member, FilePath: path, Line: 2, Kind: graph.EdgeCalls, Origin: graph.OriginASTResolved},
		// Same location, different kind: the expanded call does not match it.
		{From: caller.ID, To: member, FilePath: path, Line: 1, Kind: graph.EdgeReferences},
		{From: caller.ID, To: member, FilePath: path, Line: 2, Kind: graph.EdgeReferences},
		{From: other.ID, To: member, FilePath: path, Line: 11, Kind: graph.EdgeCalls},
		{From: denied.ID, To: member, FilePath: path, Line: 11, Kind: graph.EdgeCalls},
	}
	for line := callCount; line > 0; line-- {
		edges = append(edges, &graph.Edge{From: caller.ID, To: bare, FilePath: path, Line: line, Kind: graph.EdgeCalls})
	}

	snap := checkedNameOnlyFixture(t, []store_pebble.ParseFacts{{
		File: graph.FileMetaRow{FilePath: path, Size: 1, NodeCount: len(nodes)}, EffectiveLanguage: "typescript", Nodes: nodes, Edges: edges,
	}})
	// The supplied bound scan represents the rows after Native expansion, not
	// the storage rows. There is no primary binding at line 1.
	expanded := *primary
	expanded.Line = 1
	bound := []*graph.Edge{primary, &expanded}
	scan := func(yield func(*graph.Edge, *graph.Node) error) error {
		for _, edge := range bound {
			if err := yield(edge, caller); err != nil {
				return err
			}
		}
		return nil
	}
	// The checked scanner has no primary hit for the expanded site.
	seenExpandedCandidate := false
	require.NoError(t, snap.VisitOwnedPlaceholderSites(t.Context(), owner, graph.UnresolvedNameCandidateIDs(seed), func(edge *graph.Edge, _ *graph.Node, maybeBound bool) error {
		if edge.From == caller.ID && edge.Line == 1 && edge.Kind == graph.EdgeCalls {
			seenExpandedCandidate = true
			require.False(t, maybeBound)
		}
		return nil
	}))
	require.True(t, seenExpandedCandidate)
	admit := func(node *graph.Node) (bool, error) { return !graph.NodeIsTest(snap, node), nil }
	native := graph.New()
	native.AddBatch(nodes, edges)
	want := NewEngine(native).FindNameOnlyCandidates(seed, bound, QueryOptions{ExcludeTests: true})
	require.Equal(t, callCount+1, want.Total)
	require.Len(t, want.Edges, NameOnlyCandidateCap)
	require.Equal(t, []*graph.Node{other, caller}, want.Nodes)
	require.Equal(t, graph.EdgeReferences, want.Edges[0].Kind)
	require.Equal(t, bare, want.Edges[1].Meta["unresolved_target"])
	require.Equal(t, graph.EdgeReferences, want.Edges[2].Kind)

	count, err := FindOwnedUsageNameOnlyCandidates(t.Context(), snap, owner, seed, false, admit, scan)
	require.NoError(t, err)
	require.Equal(t, NameOnlyCandidates{Total: want.Total}, count)
	got, err := FindOwnedUsageNameOnlyCandidates(t.Context(), snap, owner, seed, true, admit, scan)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

type stubUsagePlaceholderScan func(func(*graph.Edge, *graph.Node, bool) error) error

func (scan stubUsagePlaceholderScan) VisitOwnedPlaceholderSites(_ context.Context, _ string, _ []string, yield func(*graph.Edge, *graph.Node, bool) error) error {
	return scan(yield)
}

func TestFindOwnedUsageNameOnlyCandidatesFailsClosed(t *testing.T) {
	seed := &graph.Node{ID: "seed", Name: "Pick", RepoPrefix: "repo"}
	from := &graph.Node{ID: "from", RepoPrefix: "repo"}
	candidate := &graph.Edge{From: from.ID, To: "unresolved::Pick", FilePath: "a.ts", Line: 3, Kind: graph.EdgeCalls}
	bound := *candidate
	bound.To = seed.ID
	errRead := errors.New("read failed")

	for _, failAt := range []string{"admit", "placeholder", "bound"} {
		t.Run(failAt, func(t *testing.T) {
			reader := stubUsagePlaceholderScan(func(yield func(*graph.Edge, *graph.Node, bool) error) error {
				if err := yield(candidate, from, false); err != nil {
					return err
				}
				if failAt == "placeholder" {
					return errRead
				}
				return nil
			})
			admit := func(*graph.Node) (bool, error) { return true, nil }
			if failAt == "admit" {
				admit = func(*graph.Node) (bool, error) { return true, errRead }
			}
			scan := func(yield func(*graph.Edge, *graph.Node) error) error {
				if err := yield(&bound, from); err != nil {
					return err
				}
				// A matching row is not a reason to hide a late iterator error.
				if failAt == "bound" {
					return errRead
				}
				return nil
			}
			got, err := FindOwnedUsageNameOnlyCandidates(t.Context(), reader, "repo", seed, true, admit, scan)
			require.ErrorIs(t, err, errRead)
			require.Equal(t, NameOnlyCandidates{}, got)
		})
	}
}
