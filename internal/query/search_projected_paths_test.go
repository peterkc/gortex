package query

import (
	"context"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestGatherProjectsStoredCandidatesWithoutMutatingGraph(t *testing.T) {
	g := newSubstringGraph(&graph.Node{ID: "a", Name: "Needle", Kind: graph.KindFunction})
	opts := QueryOptions{SearchProjectNode: func(n *graph.Node) *graph.Node {
		row := *n
		row.ID = "repo/" + n.ID
		return &row
	}}
	got := NewEngine(g).GatherSymbolCandidatesContext(t.Context(), "Needle", 1, opts, nil)
	if len(got) != 1 || got[0].Node.ID != "repo/a" || g.GetNode("a").ID != "a" {
		t.Fatalf("candidate must use projected identity without changing stored identity: %v", got)
	}
}

type compactNameFilterProbe struct {
	*graph.Graph
	filter graph.NameSearchFilter
}

func (p *compactNameFilterProbe) FindNodesByNameContainingFilteredContext(_ context.Context, _ string, _ int, filter graph.NameSearchFilter) ([]*graph.Node, error) {
	p.filter = filter
	return []*graph.Node{p.GetNode("a"), p.GetNode("b")}, nil
}

func TestContainingLookupReceivesProjectedOptionsAndOrdersReply(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "a", Name: "NeedleExtra", Kind: graph.KindFunction},
		&graph.Node{ID: "b", Name: "NeedleExtra", Kind: graph.KindFunction},
	)
	p := &compactNameFilterProbe{Graph: g}
	eng := NewEngine(p)
	eng.SetSearch(&contextPlainBackend{})
	eng.SetRerank(nil)
	opts := QueryOptions{
		SearchFullNameNodes:         true,
		SearchProjectedID:           func(n *graph.Node) string { return map[string]string{"a": "repo/z", "b": "repo/a"}[n.ID] },
		SearchProjectedIDLowerBound: func(id string) string { return "bound/" + id },
	}
	got := eng.GatherSymbolCandidatesContext(t.Context(), "Needle", 2, opts, nil)
	if !p.filter.FullNode {
		t.Error("containing lookup must request classification metadata")
	}
	if p.filter.ProjectedID == nil || p.filter.ProjectedID(g.GetNode("a")) != "repo/z" {
		t.Error("containing lookup must rank by projected identity before cutting the limit")
	}
	if p.filter.ProjectedIDLowerBound == nil || p.filter.ProjectedIDLowerBound("a") != "bound/a" {
		t.Error("containing lookup must receive the projected ID cutoff")
	}
	if len(got) != 2 || got[0].Node.ID != "b" || got[1].Node.ID != "a" {
		t.Fatalf("containing candidates not ordered by projected identity: %v", got)
	}
}

type projectedSubstringReadProbe struct {
	*graph.Graph
	keys   []graph.NodeSearchKey
	points []string
}

func (p *projectedSubstringReadProbe) GetNode(id string) *graph.Node {
	p.points = append(p.points, id)
	return p.Graph.GetNode(id)
}

func (p *projectedSubstringReadProbe) ScanNodeSearchKeys(_ context.Context, _ int, yield func([]graph.NodeSearchKey) bool) error {
	yield(p.keys)
	return nil
}

func TestProjectedSubstringOnlyHydratesMetadataDependentScanRows(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "contract", Name: "Needle", Kind: graph.KindContract, Language: "contract", FilePath: "a.go"},
		&graph.Node{ID: "module", Name: "Needle", Kind: graph.KindModule, FilePath: "b.go"},
	)
	p := &projectedSubstringReadProbe{Graph: g, keys: []graph.NodeSearchKey{
		{ID: "contract", Name: "Needle", Kind: graph.KindContract, FilePath: "a.go"},
		{ID: "module", Name: "Needle", Kind: graph.KindModule, FilePath: "b.go"},
	}}
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string { return "repo/" + n.ID }}
	got, err := NewEngine(p).scanSubstringCandidatesScoped(t.Context(), "Needle", "needle", 2, opts)
	if err != nil || len(got) != 2 || !slices.Equal(p.points, []string{"contract"}) {
		t.Fatalf("scan must load only the metadata-dependent row: points=%v candidates=%v err=%v", p.points, got, err)
	}
}

func TestProjectedSubstringRejectsNonmatchingRowsBeforeLimit(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "a", Name: "Unrelated", Kind: graph.KindFunction},
		&graph.Node{ID: "b", Name: "NeedleLonger", Kind: graph.KindFunction},
	)
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string { return "repo/" + n.ID }}
	got := NewEngine(g).searchSubstringScoped(t.Context(), "Needle", 1, opts)
	if ids := substringNodeIDs(got); !slices.Equal(ids, []string{"b"}) {
		t.Fatalf("nonmatching rows must not take the winner's slot: %v", ids)
	}
}
