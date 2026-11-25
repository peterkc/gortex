package resolver

import (
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Raw full and light reads share a page without downgrading full metadata.
// Logical scan charges remain identical, even for repeated/negative reads.
func TestRebuildV3CallerPageCache(t *testing.T) {
	ctx, b, _ := frontierFixture(t, 1, 0)
	const file = "repo/caller.go"
	source := &graph.Node{ID: "source", FilePath: file, Meta: map[string]any{"raw": []int{1, 2}}}
	target := &graph.Node{ID: "target", FilePath: "repo/old/target.go", Meta: map[string]any{"raw": []int64{3, 4}}}
	b.AddBatch([]*graph.Node{source, target}, []*graph.Edge{
		{From: source.ID, To: target.ID, Kind: graph.EdgeImports},
		{From: source.ID, To: "missing", Kind: graph.EdgeImports},
	})

	var reference, measured store_pebble.RebuildCallerPageStats
	uncached := b.RebuildView().WithDiagnosticCallerCache(&reference, false)
	cached := b.RebuildView().WithDiagnosticCallerCache(&measured, true)
	node := func(view store_pebble.RebuildView, id string) *graph.Node {
		t.Helper()
		n, err := view.Node(ctx, id)
		require.NoError(t, err)
		return n
	}
	imports := func(view store_pebble.RebuildView) map[string]string {
		t.Helper()
		got := map[string]string{}
		require.NoError(t, view.VisitFileImportTargets(ctx, file, func(id, path string) error {
			got[id] = path
			return nil
		}))
		return got
	}
	for _, view := range []store_pebble.RebuildView{uncached, cached} {
		require.Equal(t, source, node(view, source.ID))
		require.Equal(t, source, node(view, source.ID))
		require.Nil(t, node(view, "missing"))
		require.Nil(t, node(view, "missing"))
		want := map[string]string{target.ID: target.FilePath, "missing": ""}
		require.Equal(t, want, imports(view))
		require.Equal(t, want, imports(view))
		// Target was read light first by the import scan. A full lookup
		// cannot return that projection (which has no Meta).
		require.Equal(t, target, node(view, target.ID))
	}
	require.Equal(t, reference.CallerReads, measured.CallerReads)
	require.Equal(t, reference.CallerLogicalBytes, measured.CallerLogicalBytes)
	require.Equal(t, reference.ImportScans, measured.ImportScans)
	require.Equal(t, reference.ImportLogicalRows, measured.ImportLogicalRows)
	require.Equal(t, reference.ImportLogicalBytes, measured.ImportLogicalBytes)
	require.EqualValues(t, 2, measured.FullHits)
	require.GreaterOrEqual(t, measured.LightHits, uint64(4))
	require.Less(t, measured.CallerPhysicalReads, reference.CallerPhysicalReads)
	require.Less(t, measured.ImportPhysicalRows, reference.ImportPhysicalRows)
	require.Less(t, measured.ImportPhysicalBytes, reference.ImportPhysicalBytes)
	require.Positive(t, measured.PeakRetainedBytes)

	// An intervening page mutates both prior hits and prior misses. New
	// import edges are never cached, and neither are prior-page node rows.
	require.NoError(t, cached.ResetDiagnosticCallerPage())
	target = &graph.Node{ID: target.ID, FilePath: "repo/new/target.go", Meta: map[string]any{"fresh": true}}
	missing := &graph.Node{ID: "missing", FilePath: "repo/new"}
	b.AddBatch([]*graph.Node{target, missing, {ID: "new", FilePath: "repo/new/new.go"}}, []*graph.Edge{{From: source.ID, To: "new", Kind: graph.EdgeImports}})
	require.Equal(t, target, node(cached, target.ID))
	require.Equal(t, missing, node(cached, "missing"))
	require.Equal(t, map[string]string{target.ID: target.FilePath, "missing": missing.FilePath, "new": "repo/new/new.go"}, imports(cached))

	// The cache lends read-only pointers. A mutating reader cannot
	// silently complete the page; reset detects it and drops the cache.
	node(cached, target.ID).Meta["fresh"] = false
	require.ErrorContains(t, cached.ResetDiagnosticCallerPage(), "cached raw caller")
	require.Equal(t, target, node(cached, target.ID))
	require.NoError(t, cached.ResetDiagnosticCallerPage())
}

func TestRebuildV3PageTraceFraming(t *testing.T) {
	hit := store_pebble.LinkRequest{Kind: store_pebble.LinkName, Key: "Run", RepoPrefix: "repo", Languages: []string{"go", "typescript"}}
	miss := store_pebble.LinkRequest{Kind: store_pebble.LinkName, Key: "Missing", RepoPrefix: "repo"}
	a, b := sha256.Sum256([]byte("a")), sha256.Sum256([]byte("b"))
	digest := func(requests []store_pebble.LinkRequest, secondOrdinal int, secondPayload [32]byte, closeErr error, split bool) string {
		p := newDiagnosticPageTrace(1)
		if split {
			p.start(requests[:1])
		} else {
			p.start(requests)
		}
		p.visit(0, 0, a)
		p.visit(0, secondOrdinal, secondPayload)
		p.end(closeErr)
		if split {
			p.start(requests[1:])
			p.end(nil)
		}
		return p.digest()
	}
	requests := []store_pebble.LinkRequest{hit, miss}
	want := digest(requests, 1, b, nil, false)
	require.Equal(t, want, digest(requests, 1, b, nil, false))
	require.NotEqual(t, want, digest([]store_pebble.LinkRequest{hit}, 1, b, nil, false), "miss must remain in the trace")
	require.NotEqual(t, want, digest([]store_pebble.LinkRequest{miss, hit}, 1, b, nil, false), "request order must remain in the trace")
	require.NotEqual(t, want, digest(requests, 2, b, nil, false), "delivered ordinal must remain in the trace")
	require.NotEqual(t, want, digest(requests, 1, a, nil, false), "payload must remain in the trace")
	require.NotEqual(t, want, digest(requests, 1, b, errors.New("reducer refusal"), false), "error must remain in the trace")
	require.NotEqual(t, want, digest(requests, 1, b, nil, true), "call boundaries must remain in the trace")
}

// Both actual reader arms feed the same report hook, which stops at the
// first original page with a different digest and checkpoints the mismatch.
func TestRebuildV3PageTraceFrontier(t *testing.T) {
	ctx, b, opts := frontierFixture(t, 1, resolvePendingPageRows+1)
	b.AddNode(&graph.Node{ID: "z", Name: "Run", RepoPrefix: "repo"})
	requests := []store_pebble.LinkRequest{
		{Kind: store_pebble.LinkName, Key: "Run", RepoPrefix: "repo"},
		{Kind: store_pebble.LinkName, Key: "Missing", RepoPrefix: "repo"},
		{Kind: store_pebble.LinkName, Key: "Run", AllRepos: true},
	}
	run := func(options store_pebble.RebuildLinkOptions, arm string, expected []string) (*RebuildMainRefusalReport, int, error) {
		t.Helper()
		r := &RebuildMainRefusalReport{TraceArm: arm, TraceExpected: expected, PrefixPages: 2, started: time.Now(), Families: map[string]RebuildCandidateFamilyStats{}, PositionFamilies: map[string]uint64{}, OtherWork: &store_pebble.RebuildCallerPageStats{}}
		var mismatchCheckpoints, pages int
		r.Checkpoint = func(p *RebuildMainRefusalReport) error {
			if p.TraceMismatch != nil {
				mismatchCheckpoints++
			}
			return nil
		}
		err := runRebuildLinkFrontierWithReport(ctx, b, options, nil, func(f *rebuildLinkFrontier, _ []*graph.Edge) error {
			pages++
			var got []string
			_, err := f.candidates(ctx, requests, func(pos int, n *graph.Node) error {
				require.NotEqual(t, 1, pos, "a checked miss cannot deliver a visit")
				got = append(got, n.ID)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, []string{"initial", "z", "initial", "z"}, got)
			return nil
		}, r)
		if r.TraceMismatch != nil {
			require.Equal(t, 1, mismatchCheckpoints)
		}
		checkFrontierScratch(t, opts.ScratchParent)
		return r, pages, err
	}
	reference, pages, err := run(opts, "reference", nil)
	require.NoError(t, err)
	require.Equal(t, 2, pages)
	require.Len(t, reference.PageTraceSHA256, 2)
	require.NotEmpty(t, reference.V3BeforeClose)
	require.NotEmpty(t, reference.V3AfterClose)
	require.NotEqual(t, reference.PageTraceSHA256[0], reference.PageTraceSHA256[1], "page framing includes the page number")
	opts.V3Budget = 32 << 20
	opts.V3LiveReuse = true
	v3, pages, err := run(opts, "32", reference.PageTraceSHA256)
	require.NoError(t, err)
	require.Equal(t, 2, pages)
	require.Equal(t, reference.PageTraceSHA256, v3.PageTraceSHA256)
	require.NotEmpty(t, v3.V3BeforeClose)
	require.NotEmpty(t, v3.V3AfterClose)

	wrong := slices.Clone(reference.PageTraceSHA256)
	wrong[0] = strings.Repeat("0", 64)
	mismatch, pages, err := run(opts, "32", wrong)
	require.ErrorContains(t, err, "v3 trace mismatch at original page 1")
	require.Equal(t, 1, pages)
	require.Len(t, mismatch.PageTraceSHA256, 1)
	require.Equal(t, &RebuildTraceMismatch{Page: 1, Expected: wrong[0], Actual: reference.PageTraceSHA256[0]}, mismatch.TraceMismatch)
}

func TestRebuildV3FullTraceAndRefusals(t *testing.T) {
	expected := newDiagnosticPageTrace(1).digest()
	r := &RebuildMainRefusalReport{TraceArm: "512-off", FullTrace: true, MilestoneAt: 1, TraceExpected: []string{expected}, started: time.Now(), OtherWork: &store_pebble.RebuildCallerPageStats{}, originalHash: sha256.New(), selectedHash: sha256.New(), effectsHash: sha256.New()}
	r.recordPageTiming(&store_pebble.V3CandidateStats{FileBuildNS: 1, StageNS: 2})
	require.NoError(t, r.pageApplied())
	require.Equal(t, []string{expected}, r.PageTraceSHA256)
	require.NotNil(t, r.PrefixMilestone)
	require.Nil(t, r.pageTrace(), "stop hashing after compared prefix")
	r.recordPageTiming(&store_pebble.V3CandidateStats{FileBuildNS: 1, StageNS: 5})
	require.NoError(t, r.pageApplied())
	require.Len(t, r.PageTraceSHA256, 1)
	require.Len(t, r.PageTimings, 2)
	require.EqualValues(t, 1, r.PageTimings[0].FileBuildNS)
	require.Zero(t, r.PageTimings[1].FileBuildNS)
	require.EqualValues(t, 3, r.PageTimings[1].StageNS)
	edge := &graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls, FilePath: "x.go", Line: 1}
	reason := RebuildMainDiagnosticSemantic(errors.New("fixture refusal"))
	want := RebuildMainRefusal{Family: "wildcard_member", Key: graph.EdgeIdentityFor(edge), Error: reason.Error()}
	r.ExpectedRefusals = []RebuildMainRefusal{want, want}
	require.NoError(t, r.reject("wildcard_member", edge, reason))
	changed := *edge
	changed.To = "c"
	require.ErrorContains(t, r.reject("wildcard_member", &changed, reason), "ordinal 2")
	require.NotNil(t, r.RefusalMismatch)
	require.Equal(t, 2, r.RefusalMismatch.Ordinal)
	require.Equal(t, &want, r.RefusalMismatch.Expected)
	require.Equal(t, "c", r.RefusalMismatch.Actual.Key.To)
}
