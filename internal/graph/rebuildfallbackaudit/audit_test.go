package rebuildfallbackaudit

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestFallbackAuditCompletionAndInvalidation(t *testing.T) {
	before := &graph.Edge{From: "f", To: "unresolved::Item", Kind: graph.EdgeCalls, FilePath: "f.go", Line: 9}
	after := *before
	after.To = "item"
	ObserveEdge(V2, "first", before, &after) // inactive, no carryover
	var seen []Decision
	o := Start(func(d Decision) { seen = append(seen, d) })
	defer o.Stop()
	ObserveEdge(V2, "first", before, &after)
	ObserveEdge(V2, "first", before, &after) // U does not deduplicate
	for _, tier := range []Tier{V1, V2, V3, V4, V5, V6, V7, V8} {
		Complete(tier)
	}
	// Snapshot before marking the last observed stage. Zero is not completion.
	require.False(t, o.report.Qualified())
	Complete(V10)
	require.False(t, o.report.Qualified(), "tier completions do not prove worker success")
	Finish()
	require.True(t, o.report.Qualified())
	Invalidate(V8)
	r := o.Stop()
	require.False(t, r.Qualified())
	require.True(t, r.Invalid[V8])
	require.True(t, r.Finished)
	require.False(t, Enabled())
	require.Len(t, seen, 2)
	require.Equal(t, uint64(2), r.Counts[V2])
	require.Equal(t, uint64(0), r.Counts[V10])
	require.Equal(t, EdgeSite{"f", string(graph.EdgeCalls), "unresolved::Item", "f.go", 9}, seen[0].Before)
	require.Equal(t, "item", seen[0].After.To)
	before.To, after.To = "changed", "changed"
	require.Equal(t, "item", seen[0].After.To)
}

func TestFallbackAuditCompletedTiersDoNotQualifyIncompleteBuild(t *testing.T) {
	o := Start(nil)
	defer o.Stop()
	for _, tier := range tiers {
		Complete(tier)
	}
	r := o.Stop()
	require.False(t, r.Finished)
	require.False(t, r.Qualified())
}
