package store_pebble

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildProductDiagnosticCacheAndScratch(t *testing.T) {
	p, ctx := startLinkFixture(t, RebuildView{}, []*graph.Node{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}})
	require.NoError(t, p.CheckDiagnosticScratch(false))
	reqs := []LinkRequest{{Kind: LinkName, Key: "A"}, {Kind: LinkName, Key: "missing"}}
	stats, err := p.SelectCandidatePage(ctx, RebuildView{}, reqs, 1<<20, func(_ int, _ *graph.Node) error { return nil })
	require.NoError(t, err)
	require.Equal(t, 1, stats.ResultRows)
	before := p.V3Stats()
	require.EqualValues(t, 1, before.Pairs)
	require.EqualValues(t, 1, before.Misses)
	require.Positive(t, before.Cache.IndexBytes)
	require.Greater(t, before.Cache.Retained, before.Cache.FixedBytes+before.Cache.IndexBytes)
	require.Equal(t, before.Cache.Retained, before.Cache.PeakRetained)
	require.LessOrEqual(t, before.Cache.PeakRetained, before.Budget)
	extra := filepath.Join(p.dir, "unexpected.sst")
	require.NoError(t, os.WriteFile(extra, nil, 0600))
	require.ErrorContains(t, p.CheckDiagnosticScratch(false), "unexpected candidate scratch")
	require.NoError(t, os.Remove(extra))
	require.NoError(t, p.CheckDiagnosticScratch(false))
	require.NoError(t, p.Close())
	require.NoError(t, p.CheckDiagnosticScratch(true))
	after := p.V3Stats()
	require.True(t, after.Closed)
	require.True(t, after.ScratchRemoved)
	require.Zero(t, after.Cache.Retained)
	require.Positive(t, after.Cache.FinalDrained)
	require.Equal(t, before.Cache.Evictions, after.Cache.Evictions)
}

func TestRebuildProductDiagnosticAdmissionCounters(t *testing.T) {
	build := newBuild(t, FullProfile)
	nodes := []*graph.Node{{ID: "a", Name: "A", RepoPrefix: "r", Language: "go"}, {ID: "b", Name: "A", RepoPrefix: "r", Language: "python"}}
	build.AddBatch(nodes, nil)
	plain := build.RebuildView()
	stats := &RebuildCallerPageStats{}
	view := plain.WithCallerPageCache().WithDiagnosticCallerStats(stats)
	p, ctx := startLinkFixture(t, plain, nodes)
	defer func() { require.NoError(t, p.Close()) }()
	scoped := LinkRequest{Kind: LinkName, Key: "A", RepoPrefix: "r", Languages: []string{"go"}}
	live := LinkRequest{Kind: LinkName, Key: "A", AllRepos: true, Languages: []string{"go"}}
	check := func(req LinkRequest) {
		t.Helper()
		want, err := plain.ChargeCandidateRequest(ctx, req)
		require.NoError(t, err)
		got, err := p.ChargeCandidateRequest(ctx, view, req)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	bytesFor := func(prefix []byte) uint64 {
		t.Helper()
		var n uint64
		require.NoError(t, plain.visit(ctx, prefix, func(_ *pebble.Snapshot, r row) error { n += uint64(len(r.key) + len(r.value)); return nil }))
		return n
	}
	check(scoped)
	require.Zero(t, stats.AdmissionReads)
	require.Zero(t, stats.AdmissionBytes)
	bytes := bytesFor(keyStrings([]byte{familyName, nameRebuildScoped}, "A"))
	require.Positive(t, bytes)
	check(live)
	require.EqualValues(t, 2, stats.AdmissionReads)
	require.Equal(t, bytes, stats.AdmissionBytes) // count filtered-out python row too
	changed := *nodes[0]
	changed.Name = "Changed"
	build.AddNode(&changed)
	bytes += bytesFor(keyStrings([]byte{familyName, nameRebuildScoped}, "A", "r"))
	check(scoped)
	require.EqualValues(t, 3, stats.AdmissionReads)
	require.Equal(t, bytes, stats.AdmissionBytes)
}

func TestRebuildProductDiagnosticFlagScan(t *testing.T) {
	build := newBuild(t, FullProfile)
	nodes := []*graph.Node{
		{ID: "a", Name: "A", QualName: "q.A", RepoPrefix: "r", Language: "go"},
		{ID: "b", Name: "B", RepoPrefix: "r", Language: "go"},
	}
	build.AddBatch(nodes, nil)
	for _, id := range []string{"y", "z"} {
		bad := &graph.Node{ID: id, Name: "A", RepoPrefix: "r", Language: "python"}
		require.NoError(t, build.pending.Set(rebuildCandidateKey(nameRebuildScoped, bad), []byte("bad"), pebble.NoSync))
	}
	bad := &graph.Node{ID: "missing", Name: "C", RepoPrefix: "r"}
	require.NoError(t, build.pending.Set(rebuildCandidateKey(nameRebuildScoped, bad), []byte(bad.ID), pebble.NoSync))
	p, _ := startLinkFixture(t, build.RebuildView(), nodes)
	defer func() { require.NoError(t, p.Close()) }()
	stats := p.V3Stats()
	require.EqualValues(t, 1, stats.FlagScan.QualifiedEntries)
	require.EqualValues(t, 5, stats.FlagScan.ScopedEntries)
	require.EqualValues(t, 4, stats.FlagScan.NodeGets)
	require.EqualValues(t, 2, stats.FlagScan.FlaggedScopes)
	require.Positive(t, stats.FlagScan.ElapsedNS)
	require.GreaterOrEqual(t, stats.FileBuildNS, stats.FlagScan.ElapsedNS)
}
