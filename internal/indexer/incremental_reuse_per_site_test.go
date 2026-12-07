package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// Given A's two stored edges of one reuse key (calls to a function named
// Target, at lines 3 and 4), when both capture paths snapshot A's file and
// the fresh unresolved edges are re-bound, then the reuse applies only when
// the two stored binds are the same: one bind per key would otherwise carry
// one site's target, confidence, origin or label onto the other site.
func TestReuseCaptureKeepsOneBindPerKeyOnlyWhenEverySiteAgrees(t *testing.T) {
	const from, target, other = "a.go::A", "lib.go::Target", "other.go::Target"
	heuristic := graph.Edge{From: from, To: target, Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3, Confidence: 0.9, Origin: graph.OriginASTResolved}
	for _, tc := range []struct {
		name   string
		second func(graph.Edge) graph.Edge
		reused int
	}{
		{"identical sites", func(e graph.Edge) graph.Edge { return e }, 2},
		{"another target", func(e graph.Edge) graph.Edge { e.To = other; return e }, 0},
		{"another confidence", func(e graph.Edge) graph.Edge { e.Confidence = 1; return e }, 0},
		{"another origin", func(e graph.Edge) graph.Edge { e.Origin = graph.OriginLSPResolved; return e }, 0},
		{"another label", func(e graph.Edge) graph.Edge { e.ConfidenceLabel = "EXTRACTED"; return e }, 0},
		{"different Go restub marker", func(e graph.Edge) graph.Edge {
			e.Meta = map[string]any{"go_extern_target": "unresolved::extern::example.test/lib::Target"}
			return e
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, second := heuristic, tc.second(heuristic)
			second.Line = 4
			nodes := []*graph.Node{
				{ID: from, Kind: graph.KindFunction, Name: "A", FilePath: "a.go"},
				{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "lib.go"},
				{ID: other, Kind: graph.KindFunction, Name: "Target", FilePath: "other.go"},
			}
			fresh := func() []*graph.Edge {
				return []*graph.Edge{
					{From: from, To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3},
					{From: from, To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 4},
				}
			}

			g := graph.New()
			g.AddBatch(nodes, []*graph.Edge{&first, &second})
			reuse, _, _ := captureIncrementalState(g, "a.go")
			require.Equal(t, tc.reused, applyResolvedOutEdges(g, fresh(), reuse, nil), "captureIncrementalState")

			byID := map[string]*graph.Node{}
			for _, n := range nodes {
				byID[n.ID] = n
			}
			viewReuse, _ := captureIncrementalStateFromView(nodes[:1], map[string][]*graph.Edge{from: {&first, &second}}, byID)
			edges := fresh()
			require.Equal(t, tc.reused, applyResolvedOutEdgesFromView(edges, viewReuse, byID), "captureIncrementalStateFromView")
			if tc.reused > 0 {
				for _, e := range edges {
					require.Equal(t, heuristic.To, e.To)
					require.Equal(t, heuristic.Confidence, e.Confidence)
					require.Equal(t, heuristic.Origin, e.Origin)
				}
			}
		})
	}
}

// Given A's two stored edges of one reuse key that bind alike and differ in
// confirmation meta alone (an extractor call edge the go-types pass confirmed,
// and an edge the pass added at another line), in either order, when both
// capture paths snapshot A's file and the fresh unresolved edges are re-bound,
// then the batch capture, which carries that meta, refuses the key, and the
// point capture, which carries none, reuses the bind without moving the meta
// of either site onto the other.
func TestReuseCaptureKeepsConfirmationMetaPerSite(t *testing.T) {
	const from, target = "a.go::A", "lib.go::Target"
	confirmed := &graph.Edge{From: from, To: target, Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3, Confidence: 0.9, Origin: graph.OriginASTResolved}
	semantic.ConfirmEdge(confirmed, "go-types")
	added := semantic.NewSemanticEdge(from, target, graph.EdgeCalls, "a.go", 4, "go-types")
	require.Equal(t, []any{confirmed.Confidence, confirmed.ConfidenceLabel, confirmed.Origin}, []any{added.Confidence, added.ConfidenceLabel, added.Origin},
		"the two sites bind alike")
	nodes := []*graph.Node{
		{ID: from, Kind: graph.KindFunction, Name: "A", FilePath: "a.go"},
		{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "lib.go"},
	}
	fresh := func() []*graph.Edge {
		return []*graph.Edge{
			{From: from, To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3},
			{From: from, To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 4},
		}
	}
	for _, tc := range []struct {
		name   string
		stored []*graph.Edge
	}{
		{"confirmed first", []*graph.Edge{confirmed, added}},
		{"added first", []*graph.Edge{added, confirmed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byID := map[string]*graph.Node{}
			for _, n := range nodes {
				byID[n.ID] = n
			}
			viewReuse, _ := captureIncrementalStateFromView(nodes[:1], map[string][]*graph.Edge{from: tc.stored}, byID)
			require.Nil(t, viewReuse[reuseKey{from: from, kind: graph.EdgeCalls, name: "Target"}], "captureIncrementalStateFromView refuses the key")
			require.Zero(t, applyResolvedOutEdgesFromView(fresh(), viewReuse, byID))

			g := graph.New()
			stored := make([]*graph.Edge, 0, len(tc.stored))
			for _, e := range tc.stored {
				c := *e
				c.Meta = map[string]any{}
				for k, v := range e.Meta {
					c.Meta[k] = v
				}
				stored = append(stored, &c)
			}
			g.AddBatch(nodes, stored)
			reuse, _, _ := captureIncrementalState(g, "a.go")
			edges := fresh()
			require.Equal(t, 2, applyResolvedOutEdges(g, edges, reuse, nil), "captureIncrementalState")
			for _, e := range edges {
				require.Equal(t, target, e.To)
				for _, key := range reuseSemanticMetaKeys {
					require.NotContains(t, e.Meta, key, "line %d", e.Line)
				}
			}
		})
	}
}
