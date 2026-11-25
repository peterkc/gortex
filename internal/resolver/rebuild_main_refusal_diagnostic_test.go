package resolver

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMainRefusalDiagnosticPages(t *testing.T) {
	ctx, build, opts := frontierFixture(t, 2, 0)
	const file = "src/caller.go"
	node := func(id, name string) *graph.Node {
		return &graph.Node{ID: id, Name: name, Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo", FilePath: file}
	}
	edge := func(from, target string, line int) *graph.Edge {
		return &graph.Edge{From: from, To: "unresolved::" + target, Kind: graph.EdgeCalls, FilePath: file, Line: line,
			Origin: graph.OriginSpeculative, Confidence: 0.42, Meta: map[string]any{"payload": "unchanged"}}
	}
	goodFirst, badFirst := edge("a", "Run", 1), edge("a", "not::implemented", 2)
	goodLater, badLater := edge("z", "Run", 3), edge("z", "extern::pkg::Missing", 4)
	markedExtern := RebuildMainDiagnosticSemantic(fmt.Errorf("%w: local replacement", errRebuildMainRule))
	edges := []*graph.Edge{goodFirst, badFirst, goodLater, badLater}
	// Fill the first *original* page; these rows are not selected. The
	// selector must see two original pages, not a re-paginated subset.
	for n := range resolvePendingPageRows - 2 {
		e := edge("middle", "grpc::Ignored::Run", n+1)
		edges = append(edges, e)
	}
	build.AddBatch([]*graph.Node{node("a", "a"), node("z", "z"), node("definition", "Run")}, edges)
	want := rebuildFnPointerSaved(t, build)
	pages := 0
	selector := func(page []*graph.Edge) ([]*graph.Edge, error) {
		pages++
		if pages == 1 {
			require.Len(t, page, resolvePendingPageRows)
		} else {
			require.Equal(t, 2, pages)
			require.Len(t, page, 2)
			moved := *goodFirst
			moved.To = "definition"
			saved, err := build.RebuildView().Edge(ctx, graph.EdgeIdentityFor(&moved))
			require.NoError(t, err)
			require.Equal(t, &moved, saved, "later page sees the committed first-page move")
			old, err := build.RebuildView().Edge(ctx, graph.EdgeIdentityFor(badFirst))
			require.NoError(t, err)
			require.Equal(t, badFirst, old, "refused old row remains whole")
		}
		var selected []*graph.Edge
		for _, e := range page {
			if e.From != "middle" {
				selected = append(selected, e)
			}
		}
		return selected, nil
	}
	var report RebuildMainRefusalReport
	in := RebuildMainInputs{SelectCallers: selector, CheckGoExtern: func(path string) error {
		require.Equal(t, "pkg", path)
		return markedExtern
	}}
	require.NoError(t, RunRebuildMainRefusalDiagnostic(ctx, build, opts, in, &report))
	require.True(t, report.Complete)
	require.EqualValues(t, resolvePendingPageRows+2, report.Visited)
	require.EqualValues(t, 4, report.Selected)
	require.EqualValues(t, 4, report.Processed)
	require.EqualValues(t, 2, report.Moved)
	require.Len(t, report.Refusals, 2)
	require.Equal(t, RebuildMainRefusal{Family: "function", Key: graph.EdgeIdentityFor(badFirst), Error: fmt.Sprintf("%s: non-bare call %q in %q", errRebuildMainRule, graph.UnresolvedName(badFirst.To), badFirst.FilePath)}, report.Refusals[0])
	require.Equal(t, RebuildMainRefusal{Family: "extern", Key: graph.EdgeIdentityFor(badLater), Error: markedExtern.Error()}, report.Refusals[1])
	for _, e := range want {
		if e.From != "middle" && e.To == "unresolved::Run" {
			e.To = "definition"
		}
	}
	rebuildFnPointerSortRows(want)
	require.Equal(t, want, rebuildFnPointerSaved(t, build))
	checkFrontierScratch(t, opts.ScratchParent)
}

func TestRebuildMainRefusalDiagnosticHardStops(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unclassified", errRebuildMainRule},
		{"io", io.ErrUnexpectedEOF},
		{"resource", store_pebble.ErrRebuildLinkInputSize},
		{"view", store_pebble.ErrRebuildView},
		{"mixed", errors.Join(RebuildMainDiagnosticSemantic(errRebuildMainRule), io.ErrUnexpectedEOF)},
		{"marked_mixed", RebuildMainDiagnosticSemantic(errors.Join(errRebuildMainRule, io.ErrUnexpectedEOF))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 1, 0)
			good := &graph.Edge{From: "a", To: "unresolved::Run", Kind: graph.EdgeCalls, FilePath: "a.go"}
			bad := &graph.Edge{From: "b", To: "unresolved::extern::pkg::Missing", Kind: graph.EdgeCalls, FilePath: "b.go"}
			later := &graph.Edge{From: "z", To: "unresolved::other::Unsupported", Kind: graph.EdgeCalls, FilePath: "z.go"}
			build.AddBatch([]*graph.Node{{ID: "run", Name: "Run", Kind: graph.KindFunction, FilePath: "a.go"}}, []*graph.Edge{good, bad, later})
			want := rebuildFnPointerSaved(t, build)
			var report RebuildMainRefusalReport
			in := RebuildMainInputs{SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) { return page, nil }, CheckGoExtern: func(string) error { return tc.err }}
			require.ErrorIs(t, RunRebuildMainRefusalDiagnostic(ctx, build, opts, in, &report), tc.err)
			require.False(t, report.Complete)
			require.EqualValues(t, 3, report.Visited)
			require.EqualValues(t, 3, report.Selected)
			require.EqualValues(t, 2, report.Processed)
			require.Zero(t, report.Moved)
			require.Empty(t, report.Refusals)
			require.Equal(t, want, rebuildFnPointerSaved(t, build), "a hard error stops the entire current page")
			checkFrontierScratch(t, opts.ScratchParent)
		})
	}
	t.Run("stationarity", func(t *testing.T) {
		ctx, build, opts := frontierFixture(t, 1, 0)
		provider := rebuildProvidesTestEdge("module", "module.php", "unresolved::Impl", "Abstract", 1)
		// The alternate spelling can map to the same complete key at the
		// existing global proof. This is not a row-local semantic skip.
		ordinary := *provider
		ordinary.To = "repo::unresolved::Impl"
		ordinary.Meta = map[string]any{graph.MetaDIBinding: "bind"}
		build.AddBatch([]*graph.Node{{ID: provider.From, Language: "php", RepoPrefix: "repo", FilePath: provider.FilePath}, {ID: "defs.php::Impl", Name: "Impl", Language: "php", RepoPrefix: "repo"}}, []*graph.Edge{provider, &ordinary})
		want := rebuildFnPointerSaved(t, build)
		called := false
		in := RebuildMainInputs{SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) { called = true; return page, nil }}
		var report RebuildMainRefusalReport
		require.ErrorContains(t, RunRebuildMainRefusalDiagnostic(ctx, build, opts, in, &report), "useClass stationarity")
		require.False(t, called)
		require.False(t, report.Complete)
		require.EqualValues(t, 2, report.Visited)
		require.Zero(t, report.Selected)
		require.Empty(t, report.Refusals)
		require.Equal(t, want, rebuildFnPointerSaved(t, build))
		checkFrontierScratch(t, opts.ScratchParent)
	})
}

func TestRebuildMainRefusalDiagnosticMarkerAndCap(t *testing.T) {
	edge := &graph.Edge{From: "source", To: "unresolved::unsupported::X", Kind: graph.EdgeReads, FilePath: "source.go", Line: 10}
	marked := RebuildMainDiagnosticSemantic(errRebuildMainRule)
	var none *RebuildMainRefusalReport
	require.ErrorIs(t, none.reject("function", edge, marked), errRebuildMainRule, "canonical path remains fail-closed")
	var report RebuildMainRefusalReport
	require.NoError(t, report.reject("function", edge, marked))
	require.Equal(t, graph.EdgeIdentityFor(edge), report.Refusals[0].Key)
	// A marker behind a failed candidate/view boundary is not recoverable.
	require.ErrorIs(t, report.reject("function", edge, fmt.Errorf("%w: %w", store_pebble.ErrRebuildView, marked)), store_pebble.ErrRebuildView)
	require.Len(t, report.Refusals, 1)
	invalid := *edge
	invalid.FilePath = "bad\xff.go"
	require.ErrorContains(t, report.reject("function", &invalid, marked), "UTF-8")
	require.Len(t, report.Refusals, 1)
	oversize := *edge
	oversize.To = strings.Repeat("x", rebuildDiagnosticBytes)
	require.ErrorIs(t, report.reject("function", &oversize, marked), store_pebble.ErrRebuildLinkInputSize)
	require.Len(t, report.Refusals, 1)
	// Exercise the exact row and encoded-byte boundary without >16K
	// repeated page workloads. Overflow does not emit a partial success.
	report.Refusals = make([]RebuildMainRefusal, rebuildDiagnosticRows)
	require.ErrorIs(t, report.reject("function", edge, marked), store_pebble.ErrRebuildLinkInputSize)
	require.Len(t, report.Refusals, rebuildDiagnosticRows)
	report = RebuildMainRefusalReport{bytes: rebuildDiagnosticBytes - len(edge.From) - len(edge.To) - len(edge.Kind) - len(edge.FilePath) - len(marked.Error()) - len("function")}
	require.ErrorIs(t, report.reject("function", edge, marked), store_pebble.ErrRebuildLinkInputSize, "JSON overhead also counts")
	require.Empty(t, report.Refusals)
}
