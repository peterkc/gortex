package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestGoExternRestubFlowSources(t *testing.T) {
	const file = "repo/store/use_test.go"
	const providerFile = "repo/store/store.go"
	const target = providerFile + "::Open"
	const a = file + "::A"
	const b = file + "::B"
	const bare = "unresolved::Open"
	const qualified = "unresolved::extern::example.test/app/store::Open"
	for _, tc := range []struct {
		name       string
		secondLine int
	}{{"different_lines", 4}, {"same_line", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			provider := &graph.Node{ID: target, Name: "Open", FilePath: providerFile, Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"}
			g.AddBatch([]*graph.Node{
				provider,
				{ID: a, Name: "A", FilePath: file, Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"},
				{ID: b, Name: "B", FilePath: file, Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"},
			}, []*graph.Edge{
				{From: b, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: tc.secondLine, Meta: map[string]any{"go_extern_target": qualified}},
				{From: a, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 3},
				{From: target, To: a, Kind: graph.EdgeValueFlow, FilePath: file, Line: 3},
				{From: target, To: b, Kind: graph.EdgeValueFlow, FilePath: file, Line: tc.secondLine},
			})
			stages := []*incrementalBatchStage{{graphPath: providerFile, priorNodes: []*graph.Node{provider}}}
			carried, _ := restubIncomingRefsFromView(g, stages, loadIncrementalPriorView(g, stages), nil)
			require.Len(t, carried, 2)
			got := map[string]string{}
			for _, flow := range carried {
				got[flow.To] = flow.From
			}
			calls := map[string]string{a: callTargetFrom(t, g, a), b: callTargetFrom(t, g, b)}
			require.Equal(t, map[string]string{a: bare, b: qualified}, calls)
			want := map[string]string{a: "repo/" + bare, b: "repo/" + qualified}
			if tc.secondLine == 3 {
				want[b] = "repo/" + bare
			}
			if got[a] != want[a] || got[b] != want[b] {
				t.Fatalf("restubbed calls A=%q B=%q; carried flows A=%q B=%q; want flows A=%q B=%q", calls[a], calls[b], got[a], got[b], want[a], want[b])
			}
		})
	}
}
