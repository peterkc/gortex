package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestRebuildMCPExploreRankedParity(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 4, store_pebble.StageSearch, nil)
	f.counts(t, 3, 3)
	srv := rebuildFixtureServer(t, f, nil)
	// Save the unchanged Native facade replies. No vector or analysis data is
	// present; do not initialize a code embedder for the fixture.
	resetRerankProviderForTest(t)
	embedding.SetCodeEmbedderEnabled(false)
	srv.engine.SetRerank(rerank.NewDefault())
	const task = "seed"
	for _, op := range []string{"task", "localize"} {
		id := "native-" + op
		srv.NoteSessionToolPolicy(id, FacadeSurfaceVersion, "hide")
		frame := callToolFrame(t, srv, WithSessionID(t.Context(), id), "explore", map[string]any{"operation": op, "task": task})
		require.NotEmpty(t, rebuildWireText(t, frame, false))
		t.Logf("unmodified Native %s: %s", op, frame)
	}

	// Independent equal-coverage control: three kept source nodes and two
	// raw, checked Calls. The default-profile contains and the node-free
	// external import are deliberately not inputs. Exact hits are sorted by
	// ID (middle before seed), not derived from the serving reader or its order.
	control := graph.New()
	control.AddBatch(f.nodes[:3], f.edges[:2])
	pool := func() []*rerank.Candidate {
		return []*rerank.Candidate{
			{Node: f.nodes[1], TextRank: 0, VectorRank: -1},
			{Node: f.nodes[0], TextRank: 1, VectorRank: -1},
		}
	}
	rankContext := func() *rerank.Context {
		return &rerank.Context{
			Graph: control,
			BatchedCentrality: func(seeds, ids []string) rerank.CentralityResult {
				csr, _ := analysis.BuildBoundedAdjacencySnapshot(control, ids, 2, 4096, 16384)
				return rerank.CentralityResult{Scores: csr.PersonalizedPageRankTopK(seeds, 0, pprCacheDefaultTopK)}
			},
		}
	}
	native := rerank.NewDefault()
	want := native.Rerank(task, pool(), rankContext())
	require.Len(t, want, 2)
	for _, c := range want {
		for _, name := range []string{"semantic", "semantic_cosine", "hits", "recency", "feedback", "churn", "co_change", "community"} {
			require.Zero(t, c.Signals[name], name)
		}
		require.Positive(t, c.Signals["fan_out"])
		require.Positive(t, c.Signals["proximity"])
	}
	require.NotEqual(t, want[0].Signals["fan_in"], want[1].Signals["fan_in"])

	// A process-wide feedback entry has real ordering power on the Native
	// pipeline. Even with the same weight available, it must not reach the pin.
	srv.feedback = &feedbackManager{}
	favorite := want[1].Node.ID
	require.NoError(t, srv.feedback.Record(persistence.FeedbackEntry{Useful: []string{favorite}}))
	ctxWithFeedback := rankContext()
	ctxWithFeedback.FeedbackOf = func(id string) float64 { return srv.feedback.GetSymbolScoreForQuery(id, task) }
	require.Positive(t, ctxWithFeedback.FeedbackOf(favorite))
	native.SetWeight(rerank.SignalFeedback, 100)
	require.Equal(t, favorite, native.Rerank(task, pool(), ctxWithFeedback)[0].Node.ID)
	srv.engine.Rerank().SetWeight(rerank.SignalFeedback, 100)

	bindRebuildCountFixture(srv, f, "")
	for _, op := range []string{"task", "localize"} {
		ctx := WithSessionID(t.Context(), "pinned-"+op)
		srv.NoteSessionToolPolicy("pinned-"+op, FacadeSurfaceVersion, "hide")
		args := map[string]any{"operation": op, "task": task, "options": map[string]any{requiredCapabilitiesArgName: []string{"search.symbols"}}}
		frame := callToolFrame(t, srv, ctx, "explore", args)
		got := rebuildWireText(t, frame, false)
		require.Equal(t, wantRebuildExploreRankedWire(t, op, task, want), got)
		var wire struct {
			Result struct {
				Meta              map[string]json.RawMessage `json:"_meta"`
				StructuredContent json.RawMessage            `json:"structuredContent"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal([]byte(frame), &wire))
		require.Empty(t, wire.Result.StructuredContent)
		if op == "localize" {
			var body struct {
				Completion json.RawMessage `json:"completion"`
			}
			require.NoError(t, json.Unmarshal([]byte(got), &body))
			require.JSONEq(t, `{"version":1,"fallback_format":"{file}:{line} — {id} ({signature})","evidence":null,"contract":{"completion":`+string(body.Completion)+`,"terminal":false}}`, string(wire.Result.Meta["gortex/localization"]))
		} else {
			require.NotContains(t, wire.Result.Meta, "gortex/localization")
		}
	}
}

// The expected reply is assembled without the production candidate selector,
// projection, ring, completion, or freshness helpers. The ranking comes from
// the independent Native control, and the two ring rows are literal facts.
func wantRebuildExploreRankedWire(t *testing.T, op, task string, ranked []*rerank.Candidate) string {
	t.Helper()
	const path = "repo/src/a.go"
	const hit = "These matches are ranked over saved lexical symbol evidence in this scope. No source body or full relationship result is claimed. Continue the task."
	if op == "task" {
		out := "stage=search pending=[] complete=false index.profile=default\nEXPLORE — " + task + "\n\nRANKED LEXICAL LOCALIZATION\n" + hit + "\n"
		for i, c := range ranked {
			out += fmt.Sprintf("\n%d. seed  function  ·  %s:%d  ·  id: %s", i+1, path, c.Node.StartLine, c.Node.ID)
			if c.Node.ID == "seed" {
				out += "\n   v calls:   seed (repo/src/a.go:2)"
			} else {
				out += "\n   ^ callers: seed (repo/src/a.go:1)\n   v calls:   tail (repo/src/a.go:3)"
			}
		}
		return out
	}
	rows := make([]string, 0, len(ranked))
	ids := make([]string, 0, len(ranked))
	for i, c := range ranked {
		switch c.Node.ID {
		case "seed":
			rows = append(rows, fmt.Sprintf(`{"callees":["middle"],"file":"repo/src/a.go","id":"seed","kind":"function","line":1,"name":"seed","rank":%d}`, i+1))
		case "middle":
			rows = append(rows, fmt.Sprintf(`{"callees":["tail"],"callers":["seed"],"file":"repo/src/a.go","id":"middle","kind":"function","line":2,"name":"seed","rank":%d}`, i+1))
		default:
			t.Fatalf("unexpected control ID: %s", c.Node.ID)
		}
		ids = append(ids, fmt.Sprintf("%q", c.Node.ID))
	}
	return `{"completion":{"allowed_tool_calls":0,"contract_version":2,"enforceable":false,"instruction":"` + hit + `","required_action":"continue_task","scope":"localization","state":"localized"},"evidence":[` + strings.Join(rows, ",") + `],"files":["repo/src/a.go","repo/src/a.go"],"freshness":{"complete":false,"pending":[],"stage":"search"},"index":{"profile":"default"},"scope":"ranked_lexical","symbols":[` + strings.Join(ids, ",") + `],"terminal":false}`
}

func TestRebuildMCPExploreRankedProof(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageDerived, nil)
	srv := rebuildFixtureServer(t, f, nil)
	srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
	ctx := WithSessionID(t.Context(), t.Name())
	var opens, releases atomic.Int32
	srv.pinRebuildSnapshot = func(ctx context.Context) (RebuildSnapshotPin, error) {
		snap := f.head.OpenSnapshot()
		if opens.Add(1) == 1 {
			if _, err := f.head.PublishStage(ctx, f.search); err != nil {
				_ = snap.Close()
				return RebuildSnapshotPin{}, err
			}
		}
		return RebuildSnapshotPin{Snapshot: snap, Release: func() { releases.Add(1) }, RepoPrefix: "repo"}, nil
	}
	args := map[string]any{"operation": "localize", "task": "ctx path", requiredCapabilitiesArgName: []string{"search.symbols"}}
	pending := rebuildWireJSONContext(t, ctx, srv, "explore", args, true)
	require.Equal(t, "stage_pending", pending["error_code"])
	require.Equal(t, map[string]any{"need": "search", "published": "derived"}, pending["data"])
	delete(args, requiredCapabilitiesArgName) // Ordinary concept queries rank at checked Search.
	got := rebuildWireJSONContext(t, ctx, srv, "explore", args, false)
	require.Equal(t, "ranked_lexical", got["scope"])
	require.ElementsMatch(t, []string{"seed", "middle", "tail"}, rebuildResultIDs(t, got, "evidence"))
	require.Equal(t, int32(2), opens.Load())
	require.Equal(t, opens.Load(), releases.Load())

	// Present only in the unpinned graph; the authoritative saved miss must
	// not retry even though a live name and FTS hit are available.
	const miss = "DecoyFallback"
	srv.graph.AddNode(&graph.Node{ID: "decoy", Name: miss, FilePath: "repo/src/decoy.go", RepoPrefix: "repo", Kind: graph.KindFunction})
	fts := srv.graph.(interface{ UpsertSymbolFTS(string, string) error })
	require.NoError(t, fts.UpsertSymbolFTS("decoy", miss))
	const expectedMiss = `{"completion":{"allowed_tool_calls":0,"contract_version":2,"enforceable":false,"instruction":"No ranked lexical symbols matched in this scope. This result covers only the saved lexical symbol corpus. Continue the task.","required_action":"continue_task","scope":"localization","state":"localized"},"evidence":[],"files":[],"freshness":{"complete":false,"pending":[],"stage":"search"},"index":{"profile":"default"},"scope":"ranked_lexical","symbols":[],"terminal":false}`
	args["task"], args[requiredCapabilitiesArgName] = miss, []string{"search.symbols"}
	require.Equal(t, expectedMiss, rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), false))
	disjoint := outlineBoundContext(srv, "rank-disjoint", "", map[string]bool{"sibling": true})
	srv.NoteSessionToolPolicy("rank-disjoint", FacadeSurfaceVersion, "hide")
	args["task"] = "seed"
	require.Equal(t, expectedMiss, rebuildWireText(t, callToolFrame(t, srv, disjoint, "explore", args), false))
	unproved := stageRebuildProfile(t, store_pebble.DefaultProfile, 12, store_pebble.StageSearch, nil)
	bindRebuildCountFixture(srv, unproved, "")
	args["task"] = miss
	require.Equal(t, `{"data":{"languages":[]},"error_code":"links_not_available","freshness":{"complete":false,"coverage":"links not available: relation coverage is unproved","pending":[],"stage":"search"},"message":"links not available: relation coverage is unproved"}`,
		rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), true))
	bindRebuildCountFixture(srv, f, "")
	for _, capability := range []string{"search.content", "search.vector"} {
		args[requiredCapabilitiesArgName] = []string{"search.symbols", capability}
		require.Equal(t, `{"error_code":"unsupported","freshness":{"pending":[],"stage":"search"},"message":"view, overlay or freshness capability: unsupported operation"}`,
			rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), true))
	}
}

func TestRebuildMCPExploreRankedContractOmission(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 10, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
	ctx := WithSessionID(t.Context(), t.Name())
	args := map[string]any{"operation": "localize", "task": "seed", requiredCapabilitiesArgName: []string{"search.symbols"}}
	got := rebuildWireJSONContext(t, ctx, srv, "explore", args, false)
	require.Equal(t, []string{"seed"}, rebuildResultIDs(t, got, "evidence"))
	require.Equal(t, []any{"middle"}, got["evidence"].([]any)[0].(map[string]any)["callees"])
	require.Equal(t, map[string]any{"complete": false, "coverage": "contract coverage is incomplete in the requested scope", "pending": []any{}, "stage": "search"}, got["freshness"])

	// The saved match exists, but incomplete Contracts must not let it score.
	snap := f.head.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	isSavedMatch := func(e *graph.Edge) bool {
		return e.Kind == graph.EdgeMatches && e.From == "seed" && e.To == "tail"
	}
	require.True(t, slices.ContainsFunc(snap.GetOutEdges("seed"), isSavedMatch), "fixture must store the match")
	g := &rebuildRankGraph{ctx: ctx, snapshot: snap, owner: "repo"}
	summaries, err := g.edgeSummaries([]string{"seed"})
	require.NoError(t, err)
	require.NoError(t, snap.ReadError())
	require.Equal(t, 1, summaries["seed"].OutDegree, "count the checked Calls row, not the unproved Matches row")

	args[requiredCapabilitiesArgName] = []string{"search.symbols", "graph.incoming_edges"}
	for _, task := range []string{"seed", "DecoyFallback"} {
		args["task"] = task
		const refusal = `{"error_code":"contract_coverage_incomplete","freshness":{"complete":false,"coverage":"contract coverage is incomplete in the requested scope","pending":[],"stage":"search"},"message":"contract coverage is incomplete in the requested scope"}`
		require.Equal(t, refusal, rebuildWireText(t, callToolFrame(t, srv, ctx, "explore", args), true))
	}
}

func TestRebuildMCPExploreRankedDegree(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 11, store_pebble.StageSearch, nil)
	snap := f.head.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	candidateIDs := []string{"middle", "seed", "tail"}
	const foreign, unowned = "sibling/decoy.go::Callback", "standalone.go::Callback"
	// Check the fixture independently of the rank adapter. Neither prefix
	// alone proves ownership, and the stored node-free row is not a node.
	in := snap.GetInEdges("seed")
	require.Len(t, in, 6)
	endpoints := make(map[string]bool)
	for _, e := range in {
		endpoints[e.From] = true
	}
	require.True(t, endpoints[foreign])
	require.True(t, endpoints[unowned])
	require.Nil(t, snap.GetNode("unresolved::unknown"))
	middleOut, seedOut := snap.GetOutEdges("middle"), snap.GetOutEdges("seed")
	require.Len(t, middleOut, 4)
	for _, e := range seedOut {
		require.NotEqual(t, graph.EdgeContains, e.Kind, "default-profile structural edge must not be materialized")
	}
	g := &rebuildRankGraph{snapshot: snap, owner: "repo", ctx: t.Context()}
	summaries, err := g.edgeSummaries(candidateIDs)
	require.NoError(t, err)
	require.Zero(t, summaries["seed"].InDegree)
	require.Equal(t, 1, summaries["middle"].OutDegree)
	require.Equal(t, 3, summaries["seed"].OutDegree)

	// On the Native whole snapshot, the six impostors outrank middle even
	// though middle has the first text hit. On the lease they cannot score.
	candidates := func() []*rerank.Candidate {
		return []*rerank.Candidate{{Node: f.nodes[1], TextRank: 0, VectorRank: -1}, {Node: f.nodes[0], TextRank: 1, VectorRank: -1}}
	}
	p := rerank.New([]rerank.Signal{rerank.FanInSignal{}, rerank.BM25Signal{}}, map[string]float64{rerank.SignalFanIn: 3, rerank.SignalBM25: 1})
	require.Equal(t, "seed", p.Rerank("seed", candidates(), &rerank.Context{Graph: snap})[0].Node.ID)
	kept := p.Rerank("seed", candidates(), &rerank.Context{Graph: g, EdgeSummaries: summaries})
	require.Equal(t, "middle", kept[0].Node.ID)
	require.Equal(t, float64(1), kept[0].Signals[rerank.SignalFanIn])
	require.Zero(t, kept[1].Signals[rerank.SignalFanIn])

	// Native control: take full-decoded saved rows only between the three
	// known first-party declarations. Check the payloads before scoring.
	var admitted []*graph.Edge
	for _, e := range append(seedOut, middleOut...) {
		if slices.Contains(candidateIDs, e.To) {
			admitted = append(admitted, e)
		}
	}
	require.NoError(t, snap.ReadError())
	require.ElementsMatch(t, []*graph.Edge{f.edges[0], f.edges[1], f.edges[3], f.edges[4]}, admitted)
	control := graph.New()
	control.AddBatch(f.nodes[:3], admitted)
	summaryContext := &rerank.Context{Graph: g, EdgeSummaries: summaries}
	nativeContext := &rerank.Context{Graph: control}
	cohort := append(candidates(), &rerank.Candidate{Node: f.nodes[2], TextRank: 2, VectorRank: -1})
	summaryContext.Prepare(cohort)
	nativeContext.Prepare(cohort)
	t.Run("MinHashMetadata", func(t *testing.T) {
		signal := rerank.MinHashSignal{}
		want := map[string]float64{"middle": 0.1, "seed": 0.1, "tail": 0}
		for _, c := range cohort {
			require.Equal(t, want[c.Node.ID], signal.Contribute("seed", c, nativeContext), c.Node.ID)
			require.Equal(t, want[c.Node.ID], signal.Contribute("seed", c, summaryContext), c.Node.ID)
		}
	})
	t.Run("ProvenanceMetadata", func(t *testing.T) {
		signal := rerank.ProvenanceSignal{}
		// Tail has the unaffected inferred call and the unstamped semantic
		// reference. Use float64 weights before normalizing the average.
		inferred, semantic := 0.8, 0.6
		want := map[string]float64{"middle": (inferred - 0.5) / 0.5, "seed": 0, "tail": ((inferred+semantic)/2 - 0.5) / 0.5}
		for _, c := range cohort {
			require.Equal(t, want[c.Node.ID], signal.Contribute("seed", c, nativeContext), c.Node.ID)
			require.Equal(t, want[c.Node.ID], signal.Contribute("seed", c, summaryContext), c.Node.ID)
		}
	})

	actualCSR, err := g.proximity(candidateIDs)
	require.NoError(t, err)
	controlCSR, _ := analysis.BuildBoundedAdjacencySnapshot(control, candidateIDs, 2, 4096, 16384)
	require.Equal(t, controlCSR.PersonalizedPageRankTopK([]string{"middle"}, 0, pprCacheDefaultTopK),
		actualCSR.PersonalizedPageRankTopK([]string{"middle"}, 0, pprCacheDefaultTopK), "foreign and unknown edges cannot change proximity")
	t.Run("WeightedProximityMetadata", func(t *testing.T) {
		// Seed splits walk mass between middle (0.8) and tail (0.6).
		// Seeding middle alone never traverses the metadata-bearing edge.
		seeds := []string{"seed"}
		want := controlCSR.PersonalizedPageRankTopK(seeds, 0, pprCacheDefaultTopK)
		require.Equal(t, want, actualCSR.PersonalizedPageRankTopK(seeds, 0, pprCacheDefaultTopK))
	})

	g.owner = ""
	require.Contains(t, g.GetNodesByIDs([]string{foreign, unowned, "middle"}), unowned)
	require.Len(t, g.GetNodesByIDs([]string{foreign, unowned, "middle"}), 1)
	summaries, err = g.edgeSummaries([]string{unowned})
	require.NoError(t, err)
	require.Zero(t, summaries[unowned].OutDegree, "named targets are not admitted to a standalone lease")
}

func TestRebuildMCPExploreRankedStreaming(t *testing.T) {
	// Even the first-hop hub has more incident rows than the CSR edge cap.
	// Its many distinct non-walk endpoints count toward exact degree, but the
	// walk keeps only hub -> hop -> tail, as in the unmodified Native build.
	build := func(t *testing.T, degree int) rebuildRankWork {
		ctx := t.Context()
		const file = "repo/stream.go"
		const hub, hop, tail = "hub", "hop", "tail"
		makeNode := func(id string) *graph.Node {
			return &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "go", StartLine: 1}
		}
		nodes := []*graph.Node{makeNode(hub), makeNode(hop), makeNode(tail)}
		edges := []*graph.Edge{
			{From: hub, To: hop, Kind: graph.EdgeCalls, FilePath: file, Line: 1, Origin: graph.OriginASTResolved},
			{From: hop, To: tail, Kind: graph.EdgeCalls, FilePath: file, Line: 1, Origin: graph.OriginASTResolved},
		}
		for i := 0; i < degree; i++ {
			peer := fmt.Sprintf("peer-%05d", i)
			nodes = append(nodes, makeNode(peer))
			for _, id := range []string{hub, hop} {
				edges = append(edges, &graph.Edge{From: id, To: peer, Kind: graph.EdgeImplements, FilePath: file, Line: i + 2, Origin: graph.OriginASTResolved})
			}
		}
		b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "private"), store_pebble.DefaultProfile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, b.Close()) })
		b.AddBatch(nodes, edges)
		require.NoError(t, b.Publish(ctx))
		snapshot, err := b.OpenSnapshot()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, snapshot.Close()) })

		control := graph.New()
		control.AddBatch(nodes, edges)
		work := &rebuildRankWork{}
		g := &rebuildRankGraph{ctx: ctx, snapshot: snapshot, owner: "repo", work: work}
		ids := []string{hub, hop}
		summaries, err := g.edgeSummaries(ids)
		require.NoError(t, err)
		for _, id := range ids {
			require.Equal(t, degree+1, summaries[id].OutDegree)
			require.Equal(t, len(control.GetOutEdges(id)), summaries[id].OutDegree)
			require.Equal(t, len(control.GetInEdges(id)), summaries[id].InDegree)
		}
		// Count both the candidate and first-hop scans, but start the walk at
		// hub alone so hop cannot be treated as a root by this control.
		probeBaseline := work.probes
		got, err := g.proximity([]string{hub})
		require.NoError(t, err)
		expected, _ := analysis.BuildBoundedAdjacencySnapshot(control, []string{hub}, proximityAdjacencyDepth, rerankBoundedMaxNodes, rerankBoundedMaxEdges)
		want := expected.PersonalizedPageRankTopK([]string{hub}, 0, pprCacheDefaultTopK)
		require.Len(t, want, 3)
		require.Equal(t, want, got.PersonalizedPageRankTopK([]string{hub}, 0, pprCacheDefaultTopK))
		require.Equal(t, 3, work.probes-probeBaseline, "probe only root and eligible call targets in the walk")
		require.Zero(t, work.hydrations, "owner probes must not hydrate endpoint nodes")
		require.Equal(t, 6*(degree+1)+1, work.rows.Rows, "count physically read rows, including both wide hubs")
		require.Equal(t, 1, work.rows.PeakRows, "deliver each decoded row before reading another")
		return *work
	}
	small := build(t, 8)
	wide := build(t, 24_576)
	require.Greater(t, wide.rows.Rows, small.rows.Rows)
	require.Greater(t, wide.probes, small.probes, "degree still checks ownership of every admitted peer")
	require.Equal(t, small.rows.PeakRows, wide.rows.PeakRows)
}
