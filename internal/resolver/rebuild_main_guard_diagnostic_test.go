package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildGuardDiagnosticSpoolSpans(t *testing.T) {
	for _, threshold := range []int{1, 1 << 20} {
		g := newRebuildCrossPackageGuard(t.TempDir(), threshold)
		var work store_pebble.RebuildGuardDiagnostic
		g.spool.diagnostic = &work
		edge := &graph.Edge{From: "caller", To: "definition", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred}
		batch := []graph.EdgeReindex{{Edge: edge, OldTo: "unresolved::Call"}}
		require.NoError(t, g.Append(t.Context(), batch))
		require.EqualValues(t, 1, work.GuardAppend.Calls)
		require.EqualValues(t, 1, work.SpoolAppend.Calls)
		if threshold == 1 {
			require.EqualValues(t, 1, work.SpoolSpill.Calls)
		} else {
			require.Zero(t, work.SpoolSpill.Calls)
		}
		work = store_pebble.RebuildGuardDiagnostic{}
		require.NoError(t, g.Append(t.Context(), batch))
		require.EqualValues(t, 1, work.SpoolAppend.Calls)
		require.Zero(t, work.SpoolSpill.Calls)
		require.Zero(t, work.GuardAppend.SampleErrors)
		require.Zero(t, work.SpoolAppend.SampleErrors)
		require.Equal(t, 2, g.spool.count)
		require.NoError(t, g.Close())
	}
}

func TestRebuildGuardDiagnosticProcFields(t *testing.T) {
	got := make(map[string]uint64)
	parseGuardProc("VmRSS: 20 kB\nRssAnon: 0 kB\nRssFile: 10 MB\nAnonHugePages: -1 kB\nignored: 3 kB\n", []string{"VmRSS", "RssAnon", "RssFile", "AnonHugePages"}, true, got)
	require.Equal(t, map[string]uint64{"VmRSS": 20480, "RssAnon": 0}, got)
	got = make(map[string]uint64)
	parseGuardProc("pgfault 41\nthp_fault_alloc 2\nthp_fault_fallback invalid\nignored 6\n", []string{"pgfault", "thp_fault_alloc", "thp_fault_fallback"}, false, got)
	require.Equal(t, map[string]uint64{"pgfault": 41, "thp_fault_alloc": 2}, got)
	var s RebuildGuardBoundary
	s.readProc(t.TempDir()+"/missing", []string{"AnonHugePages"}, true, got)
	require.Len(t, s.Unavailable, 1)
}
