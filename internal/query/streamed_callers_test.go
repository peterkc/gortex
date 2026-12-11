package query

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"weak"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// Expose only the Native Go walk's Reader methods, not graph capabilities.
type streamedCallersNativeReader struct {
	graph.Reader
	nodes map[string]*graph.Node
	rows  map[string]graph.KindAdjacency
}

func (r streamedCallersNativeReader) GetNode(id string) *graph.Node      { return r.nodes[id] }
func (r streamedCallersNativeReader) GetInEdges(id string) []*graph.Edge { return r.rows[id].Edges }

func TestGetStreamedCallersNativeParity(t *testing.T) {
	nodes := map[string]*graph.Node{}
	for _, id := range []string{"seed", "alpha", "beta", "upper", "outer", "last", "empty", "test", "test#child", "outside"} {
		nodes[id] = &graph.Node{ID: id, Kind: graph.KindFunction, FilePath: id + ".go", RepoPrefix: "owned", Meta: map[string]any{"fixture": id}}
	}
	nodes["test"].Meta["is_test"] = true
	nodes["outside"].RepoPrefix = "nested-foreign"
	edge := func(from, to string, kind graph.EdgeKind, origin string, line int) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: kind, Origin: origin, FilePath: nodes[from].FilePath, Line: line}
	}
	strong := graph.OriginLSPResolved
	inferred := graph.OriginASTInferred
	aRef := edge("alpha", "seed", graph.EdgeReferences, graph.OriginTextMatched, 1)
	bCall := edge("beta", "seed", graph.EdgeMatches, strong, 2)
	aCall := edge("alpha", "seed", graph.EdgeCalls, "", 3)
	aCall.Meta = map[string]any{"semantic_source": "fixture", "site": "first"}
	aTie := edge("alpha", "seed", graph.EdgeCalls, strong, 3)
	aTie.Meta = map[string]any{"site": "second"}
	aLater := edge("alpha", "seed", graph.EdgeCalls, inferred, 4)
	bLater := edge("beta", "seed", graph.EdgeCalls, graph.OriginSpeculative, 5)
	back := edge("seed", "alpha", graph.EdgeCalls, inferred, 6)
	cross := edge("beta", "alpha", graph.EdgeCalls, inferred, 7)
	toAlpha := edge("upper", "alpha", graph.EdgeCalls, inferred, 8)
	toBeta := edge("alpha", "beta", graph.EdgeCalls, inferred, 9)
	toUpper := edge("outer", "upper", graph.EdgeCalls, inferred, 10)
	nativeRows := map[string][]*graph.Edge{
		"seed": {aRef, edge("test#child", "seed", graph.EdgeCalls, strong, 11), bCall, aCall, aTie, aLater, bLater,
			edge("outside", "seed", graph.EdgeCalls, strong, 12), edge("seed", "seed", graph.EdgeImports, "", 13)},
		"alpha": {back, cross, toAlpha}, "beta": {toBeta}, "upper": {toUpper},
		"outer": {edge("last", "outer", graph.EdgeCalls, inferred, 14)},
		"empty": {edge("seed", "empty", graph.EdgeDefines, "", 15)},
	}
	adjacency := map[string]graph.KindAdjacency{}
	for id, rows := range nativeRows {
		adjacency[id] = graph.KindAdjacency{Edges: rows, Total: len(rows)}
	}
	native := NewEngine(graph.New()).WithReader(streamedCallersNativeReader{nodes: nodes, rows: adjacency})
	selected := map[string][]*graph.Edge{"seed": {aRef, bCall, aCall, aTie, aLater, bLater}, "alpha": {back, cross, toAlpha},
		"beta": {toBeta}, "upper": {toUpper}, "outer": nativeRows["outer"]}
	for _, tc := range []struct {
		name, seed   string
		depth, limit int
		nodes        []string
		edges        []*graph.Edge
		truncated    bool
	}{
		{"seed_fills_budget", "seed", 2, 1, []string{"seed"}, nil, false},
		{"cut_at_first_stable_tie", "seed", 2, 2, []string{"seed", "alpha"}, []*graph.Edge{aCall}, true},
		{"keep_both_sites_before_last_node", "seed", 2, 3, []string{"seed", "alpha", "beta"}, []*graph.Edge{aCall, aTie, bCall}, true},
		{"unfiltered_total_orders_even_when_not_full", "seed", 1, 8, []string{"seed", "alpha", "beta"}, []*graph.Edge{aCall, aTie, bCall, aLater, aRef, bLater}, false},
		{"below_threshold_keeps_reader_order", "seed", 1, 11, []string{"seed", "alpha", "beta"}, selected["seed"], false},
		{"depth_and_limit_default_preserve_layers", "seed", -1, 0, []string{"seed", "alpha", "beta", "upper", "outer"},
			[]*graph.Edge{aRef, bCall, aCall, aTie, aLater, bLater, back, cross, toAlpha, toBeta, toUpper}, false},
		{"no_eligible_callers", "empty", 2, 2, []string{"empty"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := QueryOptions{Depth: tc.depth, Limit: tc.limit, Detail: "brief", RepoAllow: map[string]bool{"owned": true}, ExcludeTests: true}
			want := &SubGraph{Edges: tc.edges, TotalNodes: len(tc.nodes), TotalEdges: len(tc.edges), Truncated: tc.truncated}
			for _, id := range tc.nodes {
				copy := *nodes[id]
				copy.Meta = nil
				want.Nodes = append(want.Nodes, &copy)
			}
			require.Equal(t, want, native.GetCallers(tc.seed, opts), "Native Go admission must still match the frozen output")
			detached := graph.NewBFSAdmissionReader(graph.BFSAdmissionSnapshot{Nodes: nodes, Adjacency: adjacency}, nodes[tc.seed], graph.DirectionBackward)
			require.Equal(t, want, native.WithReader(detached).GetCallers(tc.seed, opts), "detached Native admission must keep the same total and order")
			got, err := GetStreamedCallers(t.Context(), tc.seed, nodes[tc.seed], opts, func(_ context.Context, id string, visit func(*graph.Edge, *graph.Node) error) (int, error) {
				for _, row := range selected[id] {
					if err := visit(row, nodes[row.From]); err != nil {
						return 0, err
					}
				}
				return len(nativeRows[id]), nil
			})
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Equal(t, tc.seed, nodes[tc.seed].Meta["fixture"], "brief did not change the pinned node")
		})
	}
}

func TestGetStreamedCallersSeedBudget(t *testing.T) {
	builtin := graph.StubID("owned", graph.StubKindBuiltin, "go", "len")
	caller := &graph.Node{ID: "caller"}
	edge := &graph.Edge{From: caller.ID, To: builtin, Kind: graph.EdgeCalls}
	scan := func(_ context.Context, id string, visit func(*graph.Edge, *graph.Node) error) (int, error) {
		require.Equal(t, builtin, id)
		return 1, visit(edge, caller)
	}
	opts := QueryOptions{Limit: 1}
	got, err := GetStreamedCallers(t.Context(), builtin, nil, opts, scan)
	require.NoError(t, err)
	require.Equal(t, &SubGraph{Nodes: []*graph.Node{caller}, Edges: []*graph.Edge{edge}, TotalNodes: 2, TotalEdges: 1, Truncated: true}, got)

	neverScan := func(context.Context, string, func(*graph.Edge, *graph.Node) error) (int, error) {
		t.Fatal("an already full or invalid seed must not scan")
		return 0, nil
	}
	got, err = GetStreamedCallers(t.Context(), caller.ID, caller, opts, neverScan)
	require.NoError(t, err)
	require.Equal(t, &SubGraph{Nodes: []*graph.Node{caller}, TotalNodes: 1}, got)
	got, err = GetStreamedCallers(t.Context(), caller.ID, nil, opts, neverScan)
	require.Error(t, err)
	require.Nil(t, got)
	got, err = GetStreamedCallers(t.Context(), "different-seed", caller, opts, neverScan)
	require.ErrorContains(t, err, `invalid seed "different-seed"`)
	require.Nil(t, got)
}

func TestGetStreamedCallersScanError(t *testing.T) {
	seed, caller := &graph.Node{ID: "seed"}, &graph.Node{ID: "caller"}
	edge := &graph.Edge{From: caller.ID, To: seed.ID, Kind: graph.EdgeCalls}
	readErr := errors.New("lease read failed")
	for _, tc := range []struct {
		name        string
		pass        int
		want        error
		betweenRows bool
	}{
		{"first_pass_read", 1, readErr, false},
		{"replay_read", 2, readErr, false},
		{"first_pass_cancelled", 1, context.Canceled, true},
		{"replay_cancelled", 2, context.Canceled, true},
		{"between_passes_cancelled", 1, context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reads := 0
			got, err := GetStreamedCallers(ctx, seed.ID, seed, QueryOptions{Depth: 1}, func(_ context.Context, _ string, visit func(*graph.Edge, *graph.Node) error) (int, error) {
				reads++
				require.NoError(t, visit(edge, caller), "first row of the pass should be accepted")
				if reads != tc.pass {
					return 1, nil
				}
				if tc.want == readErr {
					return 0, readErr
				}
				cancel()
				if tc.betweenRows {
					err := visit(edge, caller)
					require.ErrorIs(t, err, context.Canceled, "the visitor must stop the scan")
					return 0, err
				}
				// The reader may return success after its last row while the
				// request is cancelled. An accepted row is not an answer.
				return 1, nil
			})
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, got, "a failed pass cannot answer a partial success")
			require.Equal(t, tc.pass, reads, "do not start a new pass after failure")
		})
	}
}

func TestGetStreamedCallersKeepsBestFirstSites(t *testing.T) {
	seed := &graph.Node{ID: "seed"}
	alpha, beta, gamma := &graph.Node{ID: "alpha"}, &graph.Node{ID: "beta"}, &graph.Node{ID: "gamma"}
	nodes := map[string]*graph.Node{alpha.ID: alpha, beta.ID: beta, gamma.ID: gamma}
	row := func(n *graph.Node, origin string, line int) *graph.Edge {
		return &graph.Edge{From: n.ID, To: seed.ID, Kind: graph.EdgeCalls, FilePath: "main.go", Origin: origin, Line: line}
	}
	alphaStrong := row(alpha, graph.OriginLSPResolved, 20)
	gammaFirst := row(gamma, graph.OriginASTResolved, 30)
	// The stronger alpha site replaces the weak one. Gamma then pushes
	// beta out of the full selection, and its repeat falls past the cutoff.
	rows := []*graph.Edge{row(alpha, graph.OriginTextMatched, 10), row(beta, graph.OriginASTInferred, 12),
		alphaStrong, gammaFirst, row(gamma, graph.OriginASTResolved, 31)}
	got, err := GetStreamedCallers(t.Context(), seed.ID, seed, QueryOptions{Depth: 1, Limit: 3}, func(_ context.Context, id string, visit func(*graph.Edge, *graph.Node) error) (int, error) {
		require.Equal(t, seed.ID, id)
		for _, e := range rows {
			if err := visit(e, nodes[e.From]); err != nil {
				return 0, err
			}
		}
		return len(rows), nil
	})
	require.NoError(t, err)
	require.Equal(t, &SubGraph{Nodes: []*graph.Node{seed, alpha, gamma}, Edges: []*graph.Edge{alphaStrong, gammaFirst},
		TotalNodes: 3, TotalEdges: 2, Truncated: true}, got)
}

func TestGetStreamedCallersDoesNotRetainRejectedFanIn(t *testing.T) {
	seed, branch, hub, winner := &graph.Node{ID: "seed"}, &graph.Node{ID: "branch"}, &graph.Node{ID: "hub"}, &graph.Node{ID: "winner"}
	row := func(from, to *graph.Node, origin string, line int) *graph.Edge {
		return &graph.Edge{From: from.ID, To: to.ID, Kind: graph.EdgeCalls, Origin: origin, Line: line}
	}
	branchSeed, hubSeed := row(branch, seed, graph.OriginASTInferred, 1), row(hub, seed, graph.OriginLSPResolved, 2)
	branchHub, winnerHub := row(branch, hub, graph.OriginLSPResolved, 3), row(winner, hub, graph.OriginLSPResolved, 4)
	weakOrigin := graph.OriginTextMatched
	probeRow := func(visit func(*graph.Edge, *graph.Node) error) (weak.Pointer[graph.Edge], error) {
		probe := row(branch, hub, weakOrigin, 6)
		return weak.Make(probe), visit(probe, branch)
	}
	const repeat = 16_384
	got, err := GetStreamedCallers(t.Context(), seed.ID, seed, QueryOptions{Depth: 2, Limit: 4}, func(_ context.Context, id string, visit func(*graph.Edge, *graph.Node) error) (int, error) {
		switch id {
		case seed.ID:
			if err := visit(branchSeed, branch); err != nil {
				return 0, err
			}
			return 2, visit(hubSeed, hub)
		case hub.ID:
			if err := visit(branchHub, branch); err != nil {
				return 0, err
			}
			if err := visit(winnerHub, winner); err != nil {
				return 0, err
			}
			probe, err := probeRow(visit)
			if err != nil {
				return 0, err
			}
			for i := range repeat {
				if err := visit(row(branch, hub, weakOrigin, 7+2*i), branch); err != nil {
					return 0, err
				}
				if err := visit(row(winner, hub, weakOrigin, 8+2*i), winner); err != nil {
					return 0, err
				}
			}
			// Force collection while scan is still active, not after a
			// temporary fan-in collector would already have gone away.
			runtime.GC()
			if probe.Value() != nil {
				return 0, errors.New("rejected fan-in row retained while scan is open")
			}
			return 3 + 2*repeat, nil
		}
		return 0, nil
	})
	require.NoError(t, err)
	require.Equal(t, &SubGraph{Nodes: []*graph.Node{seed, branch, hub, winner}, Edges: []*graph.Edge{branchSeed, hubSeed, branchHub, winnerHub},
		TotalNodes: 4, TotalEdges: 4, Truncated: true}, got)
}
