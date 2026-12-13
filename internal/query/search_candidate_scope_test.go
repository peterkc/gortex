package query

import (
	"context"
	"fmt"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

func TestBackendPathScopePrecedesSaturationAndSupplementaryLimit(t *testing.T) {
	g := graph.New()
	backend := &contextPlainBackend{}
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("other/%03d.go::BENCH_BASELINE", i)
		g.AddNode(&graph.Node{ID: id, Name: "BENCH_BASELINE", Kind: graph.KindFunction, FilePath: fmt.Sprintf("other/%03d.go", i), RepoPrefix: "other"})
		backend.results = append(backend.results, search.SearchResult{ID: id})
	}
	target := &graph.Node{ID: "gortex/Makefile::BENCH_BASELINE", Name: "BENCH_BASELINE", Kind: graph.KindVariable, FilePath: "gortex/Makefile", RepoPrefix: "gortex"}
	g.AddNode(target)
	eng := NewEngine(g)
	eng.SetSearch(backend)
	eng.SetRerank(nil)
	opts := QueryOptions{RepoAllow: map[string]bool{"gortex": true}, SearchNodeFilter: func(n *graph.Node) bool { return n.FilePath == "gortex/Makefile" }}
	for _, q := range []string{"BENCH_BASELINE", "BENCH_BASE", "BASELINE"} {
		got := eng.SearchSymbolsRankedContext(context.Background(), q, 1, opts, nil)
		if len(got) != 1 || got[0].Node.ID != target.ID {
			t.Fatalf("%s scoped result=%v", q, got)
		}
	}
}

func TestNoBackendScopePrecedesHeapAndOnlyWinnersHydrate(t *testing.T) {
	g := graph.New()
	for i := 0; i < 400; i++ {
		g.AddNode(&graph.Node{ID: fmt.Sprintf("other/a.go::n%03d", i), Name: "needle", Kind: graph.KindFunction, FilePath: "other/a.go", RepoPrefix: "other"})
	}
	g.AddNode(&graph.Node{ID: "repo/a.go::NeedleLonger", Name: "NeedleLonger", Kind: graph.KindFunction, FilePath: "repo/a.go", RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "proj"})
	probe := &substringProbeStore{Graph: g}
	opts := QueryOptions{WorkspaceID: "ws", ProjectID: "proj", RepoAllow: map[string]bool{"repo": true}, SearchNodeFilter: func(n *graph.Node) bool { return n.FilePath == "repo/a.go" }}
	got := NewEngine(probe).searchSubstringScoped(context.Background(), "needle", 1, opts)
	if len(got) != 1 || got[0].ID != "repo/a.go::NeedleLonger" {
		t.Fatalf("scope after heap truncated winner: %v", substringNodeIDs(got))
	}
	if len(probe.hydrationBatches) != 1 || len(probe.hydrationBatches[0]) != 1 || probe.hydrationBatches[0][0] != got[0].ID {
		t.Fatalf("hydrated rejected keys: %v", probe.hydrationBatches)
	}
}

func TestNativeSubstringScopesNonmatchesBeforeScoring(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "miss", Name: "Other", Kind: graph.KindFunction},
		&graph.Node{ID: "match", Name: "Needle", Kind: graph.KindFunction},
	)
	var sawNonmatch bool
	opts := QueryOptions{SearchNodeFilter: func(n *graph.Node) bool {
		if n.ID == "miss" {
			sawNonmatch = true
			return false
		}
		return true
	}}
	got := NewEngine(g).searchSubstringScoped(t.Context(), "needle", 1, opts)
	if !sawNonmatch || len(got) != 1 || got[0].ID != "match" {
		t.Fatalf("scope must run even before scoring a nonmatch: saw=%v, winners=%v", sawNonmatch, substringNodeIDs(got))
	}
}

func TestNameSupplementKeepsGlobalExternalWorkspacePolicy(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "external::go:fmt::needle", Name: "needle", Kind: graph.KindFunction, FilePath: "external::go:fmt"})
	g.AddNode(&graph.Node{ID: "unowned/a.go::needle", Name: "needle", Kind: graph.KindFunction, FilePath: "unowned/a.go"})
	eng := NewEngine(g)
	eng.SetSearch(&contextPlainBackend{})
	eng.SetRerank(nil)
	got := eng.SearchSymbolsRankedContext(context.Background(), "needle", 1, QueryOptions{WorkspaceID: "ws", RepoAllow: map[string]bool{"repo": true}}, nil)
	if len(got) != 1 || got[0].Node.ID != "external::go:fmt::needle" {
		t.Fatalf("global external scope policy changed: %v", got)
	}
}

type missingProjectedSubstringNodeStore struct{ *graph.Graph }

func (s missingProjectedSubstringNodeStore) ScanNodeSearchKeys(_ context.Context, _ int, yield func([]graph.NodeSearchKey) bool) error {
	yield([]graph.NodeSearchKey{
		{ID: "a", Name: "Needle", Kind: graph.KindModule},
		{ID: "b", Name: "Needle", Kind: graph.KindFunction},
	})
	return nil
}

func TestProjectedSubstringContinuesAfterMissingCandidate(t *testing.T) {
	g := newSubstringGraph(&graph.Node{ID: "b", Name: "Needle", Kind: graph.KindFunction})
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string { return "repo/" + n.ID }}
	got := NewEngine(missingProjectedSubstringNodeStore{g}).searchSubstringScoped(t.Context(), "Needle", 1, opts)
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("a vanished candidate must not prevent an intact match: %v", substringNodeIDs(got))
	}
}

func TestProjectedSubstringRejectsOutOfScopeBeforeLimit(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "a", Name: "Needle", Kind: graph.KindFunction},
		&graph.Node{ID: "b", Name: "NeedleLonger", Kind: graph.KindFunction},
	)
	opts := QueryOptions{
		SearchProjectedID: func(n *graph.Node) string { return "repo/" + n.ID },
		SearchNodeFilter:  func(n *graph.Node) bool { return n.ID == "b" },
	}
	got := NewEngine(g).searchSubstringScoped(t.Context(), "Needle", 1, opts)
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("a rejected exact match must not displace an admitted prefix match: %v", substringNodeIDs(got))
	}
}

func TestSearchSortUsesProjectedID(t *testing.T) {
	nodes := []*graph.Node{{ID: "a"}, {ID: "b"}}
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string {
		return map[string]string{"a": "z", "b": "a"}[n.ID]
	}}
	opts.SortSearchNodesByID(nodes)
	if nodes[0].ID != "b" || nodes[1].ID != "a" {
		t.Fatalf("projected sort must precede stored ID order: %v", substringNodeIDs(nodes))
	}
}

type orderedProjectedSubstringStore struct{ *graph.Graph }

func (s orderedProjectedSubstringStore) ScanNodeSearchKeys(_ context.Context, _ int, yield func([]graph.NodeSearchKey) bool) error {
	yield([]graph.NodeSearchKey{
		{ID: "a", Name: "NeedleExtra", Kind: graph.KindFunction},
		{ID: "b", Name: "Needle", Kind: graph.KindFunction},
		{ID: "c", Name: "NeedleTrailing", Kind: graph.KindFunction},
	})
	return nil
}

func TestProjectedSubstringRetainsBestLimitedRows(t *testing.T) {
	g := newSubstringGraph(
		&graph.Node{ID: "a", Name: "NeedleExtra", Kind: graph.KindFunction},
		&graph.Node{ID: "b", Name: "Needle", Kind: graph.KindFunction},
		&graph.Node{ID: "c", Name: "NeedleTrailing", Kind: graph.KindFunction},
	)
	opts := QueryOptions{SearchProjectedID: func(n *graph.Node) string { return "repo/" + n.ID }}
	eng := NewEngine(orderedProjectedSubstringStore{g})
	one := eng.searchSubstringScoped(t.Context(), "Needle", 1, opts)
	if len(one) != 1 || one[0].ID != "b" {
		t.Fatalf("the later exact match must replace the first prefix match and keep out a worse one: %v", substringNodeIDs(one))
	}
	two := eng.searchSubstringScoped(t.Context(), "Needle", 2, opts)
	if len(two) != 2 || two[0].ID != "b" || two[1].ID != "a" {
		t.Fatalf("a full projected heap must keep its best rows and skip a worse later one: %v", substringNodeIDs(two))
	}
}
