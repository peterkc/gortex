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
	ctx, build, opts := frontierFixture(t, 0)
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
	report := RebuildMainRefusalReport{MilestoneAt: 1, TraceArm: "product", CheckRefusals: true, ExpectedRefusals: []RebuildMainRefusal{{Family: "function", Key: graph.EdgeIdentityFor(badFirst), Error: fmt.Sprintf("%s: non-bare call %q in %q", errRebuildMainRule, graph.UnresolvedName(badFirst.To), badFirst.FilePath)}, {Family: "extern", Key: graph.EdgeIdentityFor(badLater), Error: markedExtern.Error()}}}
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
	require.Zero(t, firstRefusal.CandidateRequestsSent)
	require.Zero(t, firstRefusal.ChildFramesSent)
	require.Zero(t, firstRefusal.ChildRoundTrips)
	require.Equal(t, graph.EdgeIdentityFor(badFirst), firstRefusal.Refusals[0].Key)
	require.True(t, final.Complete)
	require.EqualValues(t, 2, final.PagesApplied)
	require.Len(t, final.PageTimings, 2)
	require.EqualValues(t, 5, final.MemorySamples) // baseline + file build + 2 pages + final
	first, second := final.PageTimings[0], final.PageTimings[1]
	require.EqualValues(t, 1, first.Page)
	require.EqualValues(t, 2, second.Page)
	require.EqualValues(t, 1, first.GuardWork.Capture.Calls)
	require.Zero(t, second.GuardWork.Capture.Calls)
	for _, page := range []RebuildMainPageTiming{first, second} {
		require.EqualValues(t, 1, page.GuardWork.Record.Calls)
		require.EqualValues(t, 1, page.GuardWork.Link.Calls)
		require.EqualValues(t, 1, page.GuardWork.Claim.Calls)
		require.Zero(t, page.GuardWork.ClaimVisit.Calls)
		require.EqualValues(t, 1, page.GuardWork.GuardAppend.Calls)
		require.Zero(t, page.GuardWork.Record.SampleErrors)
		require.LessOrEqual(t, page.GuardWork.Record.WallNS+page.GuardWork.GuardAppend.WallNS+page.GuardWork.Capture.WallNS, page.Extra.GuardPlaceholderNS)
	}
	require.Len(t, final.GuardBoundaries, 1)
	require.EqualValues(t, 1, final.GuardBoundaries[0].Page)
	require.Positive(t, final.GuardBoundaries[0].Pending.MemTableCount)
	require.NotNil(t, final.GuardEnvironment)
	require.NotNil(t, final.Placeholder)
	require.Len(t, final.Placeholder.SHA256, 64)
	require.Zero(t, final.Placeholder.Stats.Windows) // Apply did not run
	require.Zero(t, final.Placeholder.Stats.Reindexes)
	require.Contains(t, []string{"0", "1"}, final.GuardEnvironment.CGOEnabled)
	for _, row := range final.PageTimings {
		require.Positive(t, row.Extra.PagerNS)
		require.Positive(t, row.Extra.DigestNS)
		require.Positive(t, row.Extra.ScratchCheckNS)
		require.Positive(t, row.Extra.MemorySampleNS)
		require.Positive(t, row.Extra.ReadMemStatsNS)
		require.LessOrEqual(t, row.Extra.ReadMemStatsNS, row.Extra.MemorySampleNS)
		require.Positive(t, row.Resources.HeapAllocBytes)
		require.GreaterOrEqual(t, row.Resources.MinorFaults, int64(0))
		require.GreaterOrEqual(t, row.Resources.MajorFaults, int64(0))
	}
	require.Equal(t, int64(second.Resources.HeapReleasedBytes)-int64(first.Resources.HeapReleasedBytes), second.Resources.HeapReleasedDeltaBytes)
	require.Equal(t, int64(final.FinalResources.HeapReleasedBytes)-int64(second.Resources.HeapReleasedBytes), final.FinalResources.HeapReleasedDeltaBytes)

	var before, after store_pebble.V3CandidateStats
	require.NoError(t, json.Unmarshal(final.V3BeforeClose, &before))
	require.NoError(t, json.Unmarshal(final.V3AfterClose, &after))
	require.False(t, before.Closed)
	require.True(t, after.Closed)
	require.True(t, after.ScratchRemoved)
	require.Positive(t, before.Cache.IndexBytes)
	require.GreaterOrEqual(t, before.Cache.PeakRetained, before.Cache.FixedBytes+before.Cache.IndexBytes)
	require.LessOrEqual(t, before.Cache.PeakRetained, before.Budget)
	require.Zero(t, after.Cache.Retained)
	require.Positive(t, after.Cache.FinalDrained)
	require.Equal(t, before.Cache.Evictions, after.Cache.Evictions)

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
	require.Zero(t, final.CandidateRequestsSent)
	require.Zero(t, final.ChildFramesSent)
	require.Zero(t, final.ChildRoundTrips)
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
			ctx, build, opts := frontierFixture(t, 0)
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
			ctx, build, opts := frontierFixture(t, 0)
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
		ctx, build, opts := frontierFixture(t, 0)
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

func TestRebuildProductRefusalMismatch(t *testing.T) {
	for _, mode := range []string{"unequal", "excess", "missing"} {
		t.Run(mode, func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 0)
			edge := &graph.Edge{From: "a", To: "unresolved::unknown::X", Kind: graph.EdgeCalls, FilePath: "a.go"}
			if mode != "missing" {
				build.AddEdge(edge)
			}
			report := RebuildMainRefusalReport{CheckRefusals: true, TraceArm: "product"}
			if mode != "excess" {
				report.ExpectedRefusals = []RebuildMainRefusal{{Family: "function", Key: graph.EdgeIdentityFor(edge), Error: "deliberately different"}}
			}
			in := RebuildMainInputs{SelectCallers: func(page []*graph.Edge) ([]*graph.Edge, error) { return page, nil }}
			err := RunRebuildMainRefusalDiagnostic(ctx, build, opts, in, &report)
			require.ErrorContains(t, err, "full product refusal")
			require.False(t, report.Complete)
			require.Nil(t, report.TotalPending)
			require.NotNil(t, report.RefusalMismatch)
			require.Equal(t, 1, report.RefusalMismatch.Ordinal)
			require.Zero(t, report.Moved)
			checkFrontierScratch(t, opts.ScratchParent)
		})
	}
}

func TestRebuildDiagnosticResourceIntervals(t *testing.T) {
	prior := diagnosticResourceSample{minor: 11, major: 2, memory: diagnosticMemory{GC: 5, PauseNS: 100, HeapReleased: 8192, HeapAlloc: 1024, TotalAlloc: 9000, ScavengeCPU: 1}}
	current := diagnosticResourceSample{minor: 18, major: 3, memory: diagnosticMemory{GC: 8, PauseNS: 140, HeapReleased: 4096, HeapAlloc: 2048, TotalAlloc: 9500, ScavengeCPU: 1.25}}
	got, err := current.delta(prior)
	require.NoError(t, err)
	require.Equal(t, RebuildMainPageResources{MinorFaults: 7, MajorFaults: 1, GCCycles: 3, GCPauseNS: 40, HeapReleasedBytes: 4096, HeapReleasedDeltaBytes: -4096, HeapAllocBytes: 2048, AllocatedBytes: 500, ScavengeCPUS: 0.25}, got)
	_, err = prior.delta(current)
	require.ErrorContains(t, err, "counter moved backwards")
	a := RebuildMainExtraTiming{PagerNS: 5, SelectorNS: 10, DigestNS: 4, GuardPlaceholderNS: 7, CandidateResetNS: 6, CallerResetNS: 9, MemorySampleNS: 10, ReadMemStatsNS: 3, ScratchCheckNS: 4, CheckpointNS: 12, ResourceSampleNS: 3}
	b := RebuildMainExtraTiming{PagerNS: 8, SelectorNS: 12, DigestNS: 20, GuardPlaceholderNS: 9, CandidateResetNS: 17, CallerResetNS: 18, MemorySampleNS: 12, ReadMemStatsNS: 4, ScratchCheckNS: 12, CheckpointNS: 19, ResourceSampleNS: 10}
	require.Equal(t, RebuildMainExtraTiming{PagerNS: 3, SelectorNS: 2, DigestNS: 16, GuardPlaceholderNS: 2, CandidateResetNS: 11, CallerResetNS: 9, MemorySampleNS: 2, ReadMemStatsNS: 1, ScratchCheckNS: 8, CheckpointNS: 7, ResourceSampleNS: 7}, b.delta(a))
}
