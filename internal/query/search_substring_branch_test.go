package query

import (
	"context"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestNativeSubstringDoesNotReplaceEarlierEqualRank(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "a", Name: "Needle", Kind: graph.KindFunction},
		&graph.Node{ID: "b", Name: "Needle", Kind: graph.KindFunction},
	)
	p := &projectedSubstringReadProbe{Graph: g, keys: []graph.NodeSearchKey{
		{ID: "a", Name: "Needle", Kind: graph.KindFunction},
		{ID: "b", Name: "Needle", Kind: graph.KindFunction},
	}}
	got := NewEngine(p).searchSubstringScoped(t.Context(), "Needle", 1, QueryOptions{})
	if ids := substringNodeIDs(got); !slices.Equal(ids, []string{"a"}) {
		t.Fatalf("Native tie must retain the lower stored ID: %v", ids)
	}
}

func TestProjectedSubstringRetainsWorseMatchWhileCapacityRemains(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "a", Name: "Needle", Kind: graph.KindFunction},
		&graph.Node{ID: "b", Name: "NeedleExtra", Kind: graph.KindFunction},
	)
	p := &projectedSubstringReadProbe{Graph: g, keys: []graph.NodeSearchKey{
		{ID: "a", Name: "Needle", Kind: graph.KindFunction},
		{ID: "b", Name: "NeedleExtra", Kind: graph.KindFunction},
	}}
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string { return "repo/" + n.ID }}
	got := NewEngine(p).searchSubstringScoped(t.Context(), "Needle", 2, opts)
	if ids := substringNodeIDs(got); !slices.Equal(ids, []string{"a", "b"}) {
		t.Fatalf("a lower-ranked match still fits an underfilled heap: %v", ids)
	}
}

func TestProjectedSubstringStopsReadingCancelledScanPage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &projectedSubstringReadProbe{Graph: graph.New(), keys: []graph.NodeSearchKey{
		{ID: "a", Name: "Needle", Kind: graph.KindFunction},
		{ID: "b", Name: "NeedleExtra", Kind: graph.KindFunction},
	}}
	var projected []string
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string {
		projected = append(projected, n.ID)
		cancel()
		return "repo/" + n.ID
	}}
	NewEngine(p).searchSubstringScoped(ctx, "Needle", 2, opts)
	if !slices.Equal(projected, []string{"a"}) {
		t.Fatalf("cancellation must stop projection of the rest of a returned page: %v", projected)
	}
}
