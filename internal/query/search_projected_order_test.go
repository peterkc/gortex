package query

import (
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestSubstringHeapBreaksTieByProjectedID(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "a", Name: "Needle", Kind: graph.KindFunction},
		&graph.Node{ID: "b", Name: "Needle", Kind: graph.KindFunction},
	)
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string {
		return map[string]string{"a": "repo/z", "b": "repo/a"}[n.ID]
	}}
	got := NewEngine(g).searchSubstringScoped(t.Context(), "Needle", 1, opts)
	if ids := substringNodeIDs(got); !slices.Equal(ids, []string{"b"}) {
		t.Fatalf("equal-ranked rows must retain the first projected ID: %v", ids)
	}
}

func TestHydratedSubstringRanksByProjectedIdentity(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "a", Name: "Needle", Kind: graph.KindFunction},
		&graph.Node{ID: "b", Name: "Needle", Kind: graph.KindFunction},
	)
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string {
		return map[string]string{"a": "repo/z", "b": "repo/a"}[n.ID]
	}}
	got := NewEngine(g).hydrateSubstringCandidatesScoped([]substringCandidate{{id: "a"}, {id: "b"}}, "Needle", "needle", 2, opts)
	if ids := substringNodeIDs(got); !slices.Equal(ids, []string{"b", "a"}) {
		t.Fatalf("hydrated winners must be sorted by projected ID: %v", ids)
	}
}

func TestProjectedSearchSortAllowsNilEntries(t *testing.T) {
	nodes := []*graph.Node{{ID: "b"}, nil, {ID: "a"}}
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string { return "repo/" + n.ID }}
	defer func() {
		if v := recover(); v != nil {
			t.Errorf("nil entry must not be passed to the projector: %v", v)
		}
	}()
	opts.SortSearchNodesByID(nodes)
	if nodes[0] != nil || nodes[1].ID != "a" || nodes[2].ID != "b" {
		t.Fatalf("sorted projected nodes: %v", nodes)
	}
}
