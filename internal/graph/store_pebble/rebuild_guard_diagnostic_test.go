package store_pebble

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildGuardDiagnosticPlaceholderSpans(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	const source = "unresolved::field"
	b.AddEdge(&graph.Edge{From: source, Kind: graph.EdgeArgOf, To: "argument"})
	ref := &graph.Edge{From: "caller", To: source, Kind: graph.EdgeReferences}
	b.AddEdge(ref)
	resolved := *ref
	resolved.To = "field"
	batch := []graph.EdgeReindex{{Edge: &resolved, OldTo: source}}
	b.ReindexEdges(batch)
	var work RebuildGuardDiagnostic
	p, err := b.CapturePlaceholderSourcesWithDiagnostic(ctx, 1, &work)
	require.NoError(t, err)
	defer func() { require.NoError(t, p.Close()) }()
	require.EqualValues(t, 1, work.Capture.Calls)
	require.EqualValues(t, 1, work.Put.Calls)
	require.EqualValues(t, 1, work.Flush.Calls)
	require.NoError(t, p.Record(ctx, batch))
	require.EqualValues(t, 1, work.Record.Calls)
	require.EqualValues(t, 1, work.Link.Calls)
	require.EqualValues(t, 1, work.Claim.Calls)
	require.EqualValues(t, 1, work.ClaimVisit.Calls)
	require.EqualValues(t, 1, work.ClaimRows)
	require.EqualValues(t, 1, work.DeleteRange.Calls)
	require.EqualValues(t, 2, work.Put.Calls)
	require.EqualValues(t, 2, work.Flush.Calls)
	for _, s := range []RebuildGuardSpan{work.Capture, work.Record, work.Link, work.Claim, work.ClaimVisit, work.DeleteRange, work.Put, work.Flush} {
		require.Zero(t, s.SampleErrors)
		require.GreaterOrEqual(t, s.WallNS, int64(0))
	}
	work = RebuildGuardDiagnostic{} // next page, same attached pointer
	require.NoError(t, p.Record(ctx, batch))
	require.EqualValues(t, 1, work.Claim.Calls)
	require.Zero(t, work.ClaimVisit.Calls)
	require.Zero(t, work.ClaimRows)
	require.Zero(t, work.DeleteRange.Calls)
	require.Zero(t, work.Put.Calls)
	require.Zero(t, work.Capture.Calls)
	stats, err := p.Apply(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, stats.Claimed)
	require.Equal(t, 1, stats.Reindexes)
}
