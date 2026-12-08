package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/search/rerank"
)

func bindFullPilotControl(srv *Server, f *rebuildProfileFixture, owner string) {
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID(), RepoPrefix: owner}).WithPilotAdmission(), nil
	}
}

func checkFullPilotControlRider(t *testing.T, got map[string]any, headID string) {
	t.Helper()
	require.Equal(t, map[string]any{"profile": "full"}, got["index"])
	require.IsType(t, map[string]any{}, got["freshness"])
	require.Equal(t, headID, got["freshness"].(map[string]any)["head_id"])
}

// This row check is only for the unmodified Native task evidence. The pinned
// reply is compared in full against the independent Addendum 7C projection.
var fullPilotExploreTaskRows = regexp.MustCompile(`(?m)^(?:[0-9]+\. .*  ·  id: .*|   \^ callers: .*|   v calls:   .*)$`)

func TestRebuildMVPPilotFullRankedExplore(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.FullProfile, 4, store_pebble.StageSearch, nil)
	f.counts(t, 7, 12)
	srv := rebuildFixtureServer(t, f, nil)
	resetRerankProviderForTest(t)
	embedding.SetCodeEmbedderEnabled(false)
	srv.engine.SetRerank(rerank.NewDefault())
	const task = "seed"

	// Same independent oracle as the Default test. Exact lexical hits are
	// middle, then seed. The Full graph adds the four binding nodes and the
	// structural edge. Only the node-free import is outside checked rank scope.
	control := graph.New()
	control.AddBatch(f.nodes, f.edges[:len(f.edges)-1])
	ranked := rerank.NewDefault().Rerank(task, []*rerank.Candidate{
		{Node: f.nodes[1], TextRank: 0, VectorRank: -1},
		{Node: f.nodes[0], TextRank: 1, VectorRank: -1},
	}, &rerank.Context{
		Graph: control,
		BatchedCentrality: func(seeds, ids []string) rerank.CentralityResult {
			csr, _ := analysis.BuildBoundedAdjacencySnapshot(control, ids, 2, 4096, 16384)
			return rerank.CentralityResult{Scores: csr.PersonalizedPageRankTopK(seeds, 0, pprCacheDefaultTopK)}
		},
	})
	require.Len(t, ranked, 2)
	wantTask := fullPilotExploreTaskRows.FindAllString(wantRebuildExploreRankedWire(t, "task", task, ranked), -1)
	require.Len(t, wantTask, 5)
	for _, op := range []string{"task", "localize"} {
		id := "full-explore-native-" + op
		srv.NoteSessionToolPolicy(id, FacadeSurfaceVersion, "hide")
		frame := callToolFrame(t, srv, WithSessionID(t.Context(), id), "explore", map[string]any{"operation": op, "task": task})
		t.Logf("unmodified Native %s: %s", op, frame)
		native := rebuildWireText(t, frame, false)
		require.NotEmpty(t, native)
		if op == "task" {
			require.Equal(t, wantTask, fullPilotExploreTaskRows.FindAllString(native, -1), "Native ranked task rows")
		}
	}

	bindFullPilotControl(srv, f, "repo")
	headID := mvpCallerHeadID(t, f)
	for _, op := range []string{"task", "localize"} {
		t.Run(op, func(t *testing.T) {
			srv.NoteSessionToolPolicy(t.Name(), FacadeSurfaceVersion, "hide")
			ctx := WithSessionID(t.Context(), t.Name())
			args := map[string]any{"operation": op, "task": task, "options": map[string]any{requiredCapabilitiesArgName: []string{"search.symbols"}}}
			want := wantFullPilotRankedExploreFrame(t, op, task, headID, ranked)
			got := callToolFrame(t, srv, ctx, "explore", args)
			require.JSONEq(t, want, got, "complete pinned ranked %s reply", op)
		})
	}
}

// D162 / Addendum 7C §3 replaces Native task's full-source answer, file map
// and completion prose with the ranked lexical header and hit/miss advisory.
// Localize uses the same ranked rows with no source or outline fields, scope
// ranked_lexical and open localized/continue_task completion (including host
// metadata), not Native's full-source or terminal reply. The 7C Search rider
// stays exact; Full changes only the profile label and adds the pin's head_id.
// These departures are built into want, never stripped from got.
func wantFullPilotRankedExploreFrame(t *testing.T, op, task, headID string, ranked []*rerank.Candidate) string {
	t.Helper()
	body := wantRebuildExploreRankedWire(t, op, task, ranked)
	meta := map[string]any{"gortex_facade": map[string]string{
		"canonical_tool": "explore", "facade": "explore", "operation": op, "surface_version": "facade-v1",
	}}
	if op == "task" {
		body = strings.Replace(body, "stage=search pending=[] complete=false index.profile=default\n",
			"stage=search pending=[] head_id="+headID+" complete=false index.profile=full\n", 1)
	} else {
		body = strings.Replace(body, `"freshness":{"complete":false,"pending":[],"stage":"search"},"index":{"profile":"default"}`,
			fmt.Sprintf(`"freshness":{"complete":false,"head_id":%q,"pending":[],"stage":"search"},"index":{"profile":"full"}`, headID), 1)
		var advisory struct {
			Completion json.RawMessage `json:"completion"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &advisory))
		meta["gortex/localization"] = json.RawMessage(`{"version":1,"fallback_format":"{file}:{line} — {id} ({signature})","evidence":null,"contract":{"completion":` + string(advisory.Completion) + `,"terminal":false}}`)
	}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1,
		"result": map[string]any{
			"_meta": meta, "content": []map[string]string{{"type": "text", "text": body}},
		},
	})
	require.NoError(t, err)
	return string(frame)
}

func TestRebuildMVPPilotFullGetCallers(t *testing.T) {
	native, nodes, edges := newNativeCallersBudgetFixture(t)
	pinned, _, _ := newNativeCallersBudgetFixture(t)
	// One caller per depth avoids a D61 tie. Only Full retains the closure
	// that reaches the seed through the ordinary function caller.
	closure := graph.Node{ID: "c.ts::callback", Kind: graph.KindClosure, Name: "callback", FilePath: "c.ts", StartLine: 7, Language: "typescript"}
	invoke := graph.Edge{From: closure.ID, To: nativeCallersCallerID, Kind: graph.EdgeCalls, FilePath: "c.ts", Line: 8, Origin: graph.OriginASTResolved, Confidence: 1}
	nativeClosure, nativeInvoke := closure, invoke
	native.graph.AddNode(&nativeClosure)
	native.graph.AddEdge(&nativeInvoke)
	f := publishMVPCallerFixtureForProfile(t, store_pebble.FullProfile, append(nodes, &closure), append(edges, &invoke), 53, store_pebble.StageContracts, nil, nil)
	bindFullPilotControl(pinned, f, "")
	args := map[string]any{"id": nativeCallersSeedID, "format": "json", "max_bytes": 0, "exclude_tests": true, "depth": 2}
	want := rebuildWireJSON(t, native, "get_callers", args, false)
	require.Equal(t, []string{nativeCallersSeedID, nativeCallersCallerID, closure.ID}, rebuildResultIDs(t, want, "nodes"))
	require.Len(t, want["edges"], 2)
	got := rebuildWireJSON(t, pinned, "get_callers", args, false)
	checkFullPilotControlRider(t, got, mvpCallerHeadID(t, f))
	delete(got, "index")
	delete(got, "freshness")
	require.Equal(t, want, got, "pinned callers wire rows, order and counts")
}

func TestRebuildMVPPilotFullTracePath(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.FullProfile, 8, store_pebble.StageContracts, nil)
	f.publish(t, f.outlineRelations)
	f.publish(t, f.outlineContracts)
	f.reopen(t)
	srv := rebuildFixtureServer(t, f, nil)
	viaParam := map[string]any{"source_id": "tail", "sink_id": "param", "include_references": true, "k": 1, "format": "json", "max_bytes": 0}
	shortcut := map[string]any{"source_id": "seed", "sink_id": "tail", "include_references": false, "k": 1, "format": "json", "max_bytes": 0}
	want := rebuildWireJSON(t, srv, "trace_path", viaParam, false)
	require.Equal(t, true, want["found"])
	require.Len(t, want["paths"], 1)
	path := want["paths"].([]any)[0].(map[string]any)
	require.Equal(t, []any{"tail", "seed", "param"}, path["nodes"])
	require.Len(t, path["edges"], 2)
	nativeShortcut := rebuildWireJSON(t, srv, "trace_path", shortcut, false)

	bindFullPilotControl(srv, f, "repo")
	headID := mvpCallerHeadID(t, f)
	got := rebuildWireJSON(t, srv, "trace_path", viaParam, false)
	checkFullPilotControlRider(t, got, headID)
	delete(got, "index")
	delete(got, "freshness")
	require.Equal(t, want, got, "ordered endpoint and hop rows through a Full-only parameter")

	// Same named departure as TestRebuildMCPTracePathStagesAndLease:
	// only the selected Contracts stage has the direct Matches shortcut.
	pinnedShortcut := rebuildWireJSON(t, srv, "trace_path", shortcut, false)
	checkFullPilotControlRider(t, pinnedShortcut, headID)
	require.Len(t, nativeShortcut["paths"], 1)
	require.Len(t, pinnedShortcut["paths"], 1)
	nativePath := nativeShortcut["paths"].([]any)[0].(map[string]any)
	pinnedPath := pinnedShortcut["paths"].([]any)[0].(map[string]any)
	require.Equal(t, []any{"seed", "middle", "tail"}, nativePath["nodes"])
	require.Equal(t, []any{"seed", "tail"}, pinnedPath["nodes"])
	require.Equal(t, []any{
		map[string]any{"from": "seed", "to": "middle", "kind": "calls", "origin": "ast_inferred", "tier": "heuristic"},
		map[string]any{"from": "middle", "to": "tail", "kind": "calls", "origin": "ast_inferred", "tier": "heuristic"},
	}, nativePath["edges"])
	require.Equal(t, []any{
		map[string]any{"from": "seed", "to": "tail", "kind": "matches", "origin": "ast_resolved", "tier": "ast"},
	}, pinnedPath["edges"])
	delete(nativeShortcut, "paths")
	delete(pinnedShortcut, "paths")
	delete(pinnedShortcut, "index")
	delete(pinnedShortcut, "freshness")
	require.Equal(t, nativeShortcut, pinnedShortcut, "only the route and pin disclosure differ")
}
