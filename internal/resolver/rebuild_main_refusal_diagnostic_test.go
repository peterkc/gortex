package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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
	seen := make(map[graph.EdgeIdentity]bool)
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
			key := graph.EdgeIdentityFor(e)
			require.False(t, seen[key], "original row replayed: %v", key)
			seen[key] = true
			if e.From != "middle" {
				selected = append(selected, e)
			}
		}
		return selected, nil
	}
	var firstRefusal, final RebuildMainRefusalReport
	report := RebuildMainRefusalReport{MilestoneAt: 1}
	report.Checkpoint = func(p *RebuildMainRefusalReport) error {
		// Capture actual serialized snapshots, not the mutable report pointer.
		if len(p.Refusals) == 1 && firstRefusal.Refusals == nil {
			raw, err := json.Marshal(p)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &firstRefusal))
		}
		if p.Complete {
			raw, err := json.Marshal(p)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &final))
		}
		return nil
	}
	in := RebuildMainInputs{SelectCallers: selector, CheckGoExtern: func(path string) error {
		require.Equal(t, "pkg", path)
		return markedExtern
	}}
	require.NoError(t, RunRebuildMainRefusalDiagnostic(ctx, build, opts, in, &report))
	require.True(t, report.Complete)
	require.Len(t, seen, len(edges))
	for _, e := range edges {
		require.True(t, seen[graph.EdgeIdentityFor(e)], "original row missed: %v", graph.EdgeIdentityFor(e))
	}
	require.EqualValues(t, resolvePendingPageRows+2, report.Visited)
	require.NotNil(t, report.TotalPending)
	require.Equal(t, report.Visited, *report.TotalPending)
	require.False(t, firstRefusal.Complete)
	require.Nil(t, firstRefusal.TotalPending)
	require.EqualValues(t, resolvePendingPageRows, firstRefusal.Visited)
	require.EqualValues(t, 2, firstRefusal.Selected)
	require.EqualValues(t, 2, firstRefusal.Processed)
	require.Zero(t, firstRefusal.Moved, "first page has not committed yet")
	require.EqualValues(t, 1, firstRefusal.CandidateCalls)
	require.EqualValues(t, 1, firstRefusal.CandidateRequestsSubmitted)
	require.EqualValues(t, 1, firstRefusal.CandidateRequestsSent)
	require.EqualValues(t, 1, firstRefusal.ChildFramesSent)
	require.EqualValues(t, 1, firstRefusal.ChildRoundTrips)
	require.Equal(t, graph.EdgeIdentityFor(badFirst), firstRefusal.Refusals[0].Key)
	require.True(t, final.Complete)
	require.EqualValues(t, 2, final.PagesApplied)
	require.NotNil(t, final.PrefixMilestone)
	p := final.PrefixMilestone
	require.EqualValues(t, 1, p.PagesApplied)
	require.EqualValues(t, resolvePendingPageRows, p.Visited)
	require.EqualValues(t, 2, p.Processed)
	require.EqualValues(t, 1, p.Moved)
	require.Equal(t, 1, p.RefusalCount)
	wantRefusal := sha256.New()
	require.NoError(t, diagnosticHashRecord(wantRefusal, report.Refusals[0]))
	require.Equal(t, fmt.Sprintf("%x", wantRefusal.Sum(nil)), p.RefusalsSHA)
	require.NotEqual(t, p.EffectsSHA, final.EffectsSHA)
	require.EqualValues(t, 1, p.CandidateCalls)
	require.EqualValues(t, 1, p.Families["function"].Calls)

	require.False(t, final.PrefixSuccess)
	require.Len(t, final.EffectsSHA, 64)
	require.Len(t, final.OriginalSHA, 64)
	require.Len(t, final.SelectedSHA, 64)
	require.EqualValues(t, 2, final.CandidateCalls)
	require.EqualValues(t, 2, final.CandidateRequestsSubmitted)
	require.EqualValues(t, 2, final.CandidateRequestsSent)
	require.EqualValues(t, 2, final.ChildFramesSent)
	require.EqualValues(t, 2, final.ChildRoundTrips)
	require.GreaterOrEqual(t, final.ElapsedMillis, firstRefusal.ElapsedMillis)
	require.Equal(t, report.Refusals, final.Refusals)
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

func TestRebuildMainRefusalDiagnosticProgressStops(t *testing.T) {
	for _, tc := range []struct {
		name     string
		writeErr error
	}{
		{name: "canceled"},
		{name: "checkpoint_error", writeErr: io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 1, 0)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			bad := &graph.Edge{From: "a", To: "unresolved::unknown::X", Kind: graph.EdgeCalls, FilePath: "a.go"}
			later := &graph.Edge{From: "z", To: "unresolved::Run", Kind: graph.EdgeCalls, FilePath: "z.go"}
			build.AddBatch([]*graph.Node{{ID: "a", Language: "go", FilePath: "a.go"}}, []*graph.Edge{bad, later})
			want := rebuildFnPointerSaved(t, build)
			var checkpoints []RebuildMainRefusalReport
			report := RebuildMainRefusalReport{Checkpoint: func(p *RebuildMainRefusalReport) error {
				require.False(t, p.Complete)
				raw, err := json.Marshal(p)
				require.NoError(t, err)
				var snapshot RebuildMainRefusalReport
				require.NoError(t, json.Unmarshal(raw, &snapshot))
				checkpoints = append(checkpoints, snapshot)
				if len(p.Refusals) == 1 {
					if tc.writeErr != nil {
						return tc.writeErr
					}
					cancel()
				}
				return nil
			}}
			in := RebuildMainInputs{SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) { return page, nil }}
			err := RunRebuildMainRefusalDiagnostic(ctx, build, opts, in, &report)
			wantErr := tc.writeErr
			if wantErr == nil {
				wantErr = context.Canceled
			}
			require.ErrorIs(t, err, wantErr)
			require.False(t, report.Complete)
			last := checkpoints[len(checkpoints)-1]
			require.False(t, last.Complete)
			require.Nil(t, last.TotalPending)
			require.EqualValues(t, 2, last.Visited)
			require.EqualValues(t, 2, last.Selected)
			require.EqualValues(t, 1, last.Processed)
			require.Zero(t, last.Moved)
			require.Len(t, last.Refusals, 1)
			require.Equal(t, graph.EdgeIdentityFor(bad), last.Refusals[0].Key)
			refusalCheckpoints := 0
			for _, p := range checkpoints {
				if len(p.Refusals) != 0 {
					refusalCheckpoints++
				}
			}
			if tc.writeErr != nil {
				require.Equal(t, 1, refusalCheckpoints, "failed checkpoint not retried")
			} else {
				require.Equal(t, 2, refusalCheckpoints, "cancellation still attempts final checkpoint")
			}
			require.Equal(t, want, rebuildFnPointerSaved(t, build))
			checkFrontierScratch(t, opts.ScratchParent)
		})
	}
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

func TestRebuildMainRefusalDiagnosticTypeBatch(t *testing.T) {
	ctx, build, opts := frontierFixture(t, 1, 0)
	const cs, php, goFile = "a.cs", "b.php", "z.go"
	nodes := []*graph.Node{
		typeTestNode("a", "Caller", graph.KindFunction, "csharp", cs),
		typeTestNode("b", "Caller", graph.KindFunction, "php", php),
		typeTestNode("z", "Caller", graph.KindFunction, "go", goFile),
		testNamespacedType("cs-other", "User", "csharp", "Other"),
		testNamespacedType("cs-model", "User", "csharp", "Model"),
		testNamespacedType("php-user", "User", "php", "Model"),
		typeTestNode("go-A", "A", graph.KindType, "go", goFile),
	}
	badCSharp := typeTestEdge("a", cs, "User", graph.EdgeReferences, "")
	badPHP := typeTestEdge("b", php, "Nickname", graph.EdgeTypedAs, `Model\User`)
	goodFirst := typeTestEdge("a", cs, "User", graph.EdgeImplements, "Model.User")
	goodLater := typeTestEdge("z", goFile, "A", graph.EdgeReferences, "")
	build.AddBatch(nodes, []*graph.Edge{badCSharp, goodFirst, badPHP, goodLater})
	want := rebuildFnPointerSaved(t, build)
	var report RebuildMainRefusalReport
	in := RebuildMainInputs{SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) { return page, nil }}
	require.NoError(t, RunRebuildMainRefusalDiagnostic(ctx, build, opts, in, &report))
	require.True(t, report.Complete)
	require.EqualValues(t, 4, report.Processed)
	require.EqualValues(t, 2, report.Moved)
	require.EqualValues(t, 1, report.TypePrimaryCalls)
	require.EqualValues(t, 4, report.TypePrimaryPositions)
	require.EqualValues(t, 1, report.CandidateCalls)
	require.EqualValues(t, 4, report.CandidateRequestsSubmitted)
	require.EqualValues(t, 4, report.CandidateRequestsSent)
	require.EqualValues(t, 1, report.ChildRoundTrips)
	require.Len(t, report.Refusals, 2)
	require.Equal(t, graph.EdgeIdentityFor(badCSharp), report.Refusals[0].Key)
	require.Equal(t, "type_or_function", report.Refusals[0].Family)
	require.Contains(t, report.Refusals[0].Error, "needs C# namespace visibility")
	require.Equal(t, graph.EdgeIdentityFor(badPHP), report.Refusals[1].Key)
	require.Equal(t, "hierarchy_type", report.Refusals[1].Family)
	require.Contains(t, report.Refusals[1].Error, "needs page name scopes")
	for _, e := range want {
		switch graph.EdgeIdentityFor(e) {
		case graph.EdgeIdentityFor(goodFirst):
			e.To = "cs-model"
		case graph.EdgeIdentityFor(goodLater):
			e.To = "go-A"
		}
	}
	rebuildFnPointerSortRows(want)
	require.Equal(t, want, rebuildFnPointerSaved(t, build))
	checkFrontierScratch(t, opts.ScratchParent)
}

func TestRebuildMainRefusalDiagnosticPostApplyPrefix(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprint("empty=", empty), func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 1, 0)
			good := &graph.Edge{From: "a", To: "unresolved::Run", Kind: graph.EdgeCalls, FilePath: "a.go"}
			checked := &graph.Edge{From: "a", To: "unresolved::ctx.Done()", Kind: graph.EdgeRecvs, FilePath: "a.go", Origin: graph.OriginASTInferred}
			bad := &graph.Edge{From: "a", To: "unresolved::unsupported::Name", Kind: graph.EdgeCalls, FilePath: "a.go"}
			later := &graph.Edge{From: "z", To: "unresolved::Run", Kind: graph.EdgeCalls, FilePath: "z.go"}
			edges := []*graph.Edge{good, checked, bad, later}
			for n := range resolvePendingPageRows - 3 {
				edges = append(edges, &graph.Edge{From: "middle", To: "unresolved::grpc::Ignored::Run", Kind: graph.EdgeCalls, FilePath: "middle.go", Line: n + 1})
			}
			build.AddBatch([]*graph.Node{{ID: "a", Language: "go", FilePath: "a.go"}, {ID: "run", Name: "Run", Kind: graph.KindFunction, Language: "go", FilePath: "a.go"}}, edges)
			var report RebuildMainRefusalReport
			report.PrefixPages = 1
			pages := 0
			in := RebuildMainInputs{SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) {
				pages++
				require.Equal(t, 1, pages)
				require.Len(t, page, resolvePendingPageRows)
				if empty {
					return nil, nil
				}
				return page[:3], nil
			}}
			require.NoError(t, RunRebuildMainRefusalDiagnostic(ctx, build, opts, in, &report))
			require.True(t, report.PrefixSuccess)
			require.False(t, report.Complete)
			require.Nil(t, report.TotalPending)
			require.EqualValues(t, 1, report.PagesApplied)
			require.EqualValues(t, resolvePendingPageRows, report.Visited)
			require.Equal(t, report.Processed, report.Selected)
			require.Len(t, report.EffectsSHA, 64)
			if !empty {
				require.EqualValues(t, 3, report.Selected)
				require.EqualValues(t, 1, report.Moved)
				require.EqualValues(t, 2, report.CandidateCalls, "H96 checked full-name miss makes a real lookup")
				require.Len(t, report.Refusals, 1)
				require.Equal(t, graph.EdgeIdentityFor(bad), report.Refusals[0].Key)
				require.EqualValues(t, 1, report.ChildSSTs)
				require.EqualValues(t, 1, report.OrderSSTs)
				require.Positive(t, report.ChildSSTBytes)
				require.Positive(t, report.OrderSSTBytes)
				require.EqualValues(t, 2, report.Families["function"].Calls)
				moved := *good
				moved.To = "run"
				actual, err := build.RebuildView().Edge(ctx, graph.EdgeIdentityFor(&moved))
				require.NoError(t, err)
				require.NotNil(t, actual)
				want := sha256.New()
				require.NoError(t, diagnosticHashRecord(want, graph.EdgeReindex{Edge: actual, OldTo: good.To, OldKind: good.Kind}))
				require.Equal(t, fmt.Sprintf("%x", want.Sum(nil)), report.EffectsSHA)
			} else {
				require.Zero(t, report.Processed)
				require.Zero(t, report.Moved)
				require.Zero(t, report.CandidateCalls)
				require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(nil)), report.EffectsSHA)
			}
			actual, err := build.RebuildView().Edge(ctx, graph.EdgeIdentityFor(later))
			require.NoError(t, err)
			require.Equal(t, later, actual)
			actual, err = build.RebuildView().Edge(ctx, graph.EdgeIdentityFor(checked))
			require.NoError(t, err)
			require.Equal(t, checked, actual)
			checkFrontierScratch(t, opts.ScratchParent)
		})
	}
}

func TestRebuildMainDiagnosticCShadow(t *testing.T) {
	name := store_pebble.LinkRequest{Kind: store_pebble.LinkName, Key: "K", RepoPrefix: "r", Languages: []string{"go"}}
	other := name
	other.Languages = []string{"go", "python"}
	live := name
	live.AllRepos = true
	var c RebuildCandidateShadow
	requests := []store_pebble.LinkRequest{name, name, other, live}
	keys, hit, err := c.begin(requests)
	require.NoError(t, err)
	require.False(t, hit)
	require.EqualValues(t, 1, c.Duplicates)
	require.Zero(t, c.EligibleHits)
	c.finish(requests, keys, hit, store_pebble.CandidatePageObservation{PositionBytes: []uint64{100, 100, 0, 50}, FrameNS: 10})
	require.EqualValues(t, 3, c.AdmittedEntries)
	require.Zero(t, c.ReusableFrameNS)
	keys, hit, err = c.begin(requests)
	require.NoError(t, err)
	require.True(t, hit)
	c.finish(requests, keys, hit, store_pebble.CandidatePageObservation{PositionBytes: []uint64{100, 100, 0, 50}, FrameNS: 20})
	require.EqualValues(t, 4, c.EligibleHits)
	require.EqualValues(t, 1, c.ReusableFrames)
	require.EqualValues(t, 20, c.ReusableFrameNS)
	oversized := name
	oversized.Key = "oversized"
	keys, hit, err = c.begin([]store_pebble.LinkRequest{oversized})
	require.NoError(t, err)
	require.False(t, hit)
	c.finish([]store_pebble.LinkRequest{oversized}, keys, hit, store_pebble.CandidatePageObservation{PositionBytes: []uint64{shadowByteCap}, FrameNS: 5})
	require.EqualValues(t, 1, c.CapExcluded)
	keys, hit, err = c.begin([]store_pebble.LinkRequest{oversized})
	require.NoError(t, err)
	require.False(t, hit)
	c.resetPage()
	keys, hit, err = c.begin([]store_pebble.LinkRequest{name})
	require.NoError(t, err)
	require.False(t, hit)
	require.Zero(t, c.entries)
	require.Zero(t, c.bytes)
}
