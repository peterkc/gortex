package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const summaryWirePath = "repo/summary.ts"

func summaryWireFacts() store_pebble.ParseFacts {
	const file = summaryWirePath
	const target = file + "::Target"
	const caller = file + "::caller"
	nodes := []*graph.Node{
		{ID: target, Name: "Target", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 1},
		{ID: caller, Name: "caller", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo", Language: "typescript", StartLine: 2},
	}
	return store_pebble.ParseFacts{EffectiveLanguage: "typescript", Nodes: nodes,
		Edges: []*graph.Edge{{From: caller, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginASTResolved, Confidence: 1}},
		File:  graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}}
}

func TestRebuildMVPFileSummaryPinnedProfile(t *testing.T) {
	// Keep this focused on JSON field bytes, not Native's node ordering.
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	facts := summaryWireFacts()
	facts.Nodes[0].Meta = map[string]any{"exact_integer": int64(1<<53 + 1)}
	full := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	def := publishMVPUsageFixture(t, facts, store_pebble.DefaultProfile)
	native := serverForGraph(t, usageWireNativeGraph(facts))
	marked := serverForGraph(t, usageWireNativeGraph(facts)) // Native could answer if the pin fell through.
	marked.pinRebuildAllowsPilot = true
	selected := full
	marked.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{Snapshot: selected.head.OpenSnapshotWithPublicationID(), RepoPrefix: "repo"}).WithPilotAdmission(), nil
	}
	const sid = "file-summary-profile-facade"
	for _, srv := range []*Server{native, marked} {
		srv.NoteSessionToolPolicy(sid, FacadeSurfaceVersion, "hide")
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"get_file_summary", map[string]any{"path": summaryWirePath, "format": "json", "max_bytes": 0}},
		{"read", map[string]any{"operation": "summary", "target": map[string]any{"file": summaryWirePath}, "output": map[string]any{"format": "json", "max_bytes": 0}}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			ctx := t.Context()
			output := tc.args
			if tc.tool == "read" {
				ctx = WithSessionID(ctx, sid)
				output = tc.args["output"].(map[string]any)
			}
			want := usageWirePayload(t, native, ctx, tc.tool, tc.args, 0)
			require.Equal(t, json.RawMessage("2"), want["total_nodes"])
			require.Equal(t, json.RawMessage("1"), want["total_edges"])
			require.Contains(t, string(want["nodes"]), `"exact_integer":9007199254740993`)
			selected = full
			got := usageWirePayload(t, marked, ctx, tc.tool, tc.args, 0)
			usageWireStripRider(t, got, full)
			delete(want, "etag") // R3 deliberately gives the pin a different validator.
			delete(got, "etag")
			require.Equal(t, want, got, "match the Native wire fields outside the validator and pin rider")

			const capBytes = 4096
			output["max_bytes"] = capBytes
			capped := usageWirePayload(t, marked, ctx, tc.tool, tc.args, capBytes)
			usageWireStripRider(t, capped, full)
			delete(capped, "etag")
			require.Equal(t, want, capped, "keep the Native wire fields when the rider also fits the cap")
			output["max_bytes"] = 0

			selected = def
			frame := callToolFrame(t, marked, ctx, tc.tool, tc.args)
			require.Contains(t, frame, `"isError":true`, "Default must refuse even though the Native graph can answer")
			var refusal StructuredError
			require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, true)), &refusal))
			require.Equal(t, ErrorCode("unsupported"), refusal.ErrorCode)
			require.Contains(t, refusal.Message, "needs the Full profile (head profile: default)")
		})
	}
}

func TestRebuildMVPFileSummaryFullProfileFacts(t *testing.T) {
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	ctx := t.Context()
	facts := summaryWireFacts()
	target, caller := facts.Nodes[0], facts.Nodes[1]
	target.Kind = graph.KindType
	param := &graph.Node{ID: caller.ID + "::input", Name: "input", Kind: graph.KindParam,
		FilePath: summaryWirePath, RepoPrefix: "repo", Language: "typescript", StartLine: 2}
	facts.Nodes = append(facts.Nodes, param)
	facts.File.NodeCount = len(facts.Nodes)
	facts.Edges[0].Kind = graph.EdgeReturns
	wantReturns := []summaryOrderRow{{caller.ID, target.ID, graph.EdgeReturns, 2}}

	full := publishMVPUsageFixture(t, facts, store_pebble.FullProfile)
	def := publishMVPUsageFixture(t, facts, store_pebble.DefaultProfile)
	for _, f := range []*rebuildProfileFixture{full, def} {
		snap := f.head.OpenSnapshotWithPublicationID()
		t.Cleanup(func() { require.NoError(t, snap.Close()) })
		nodes := make(map[string]graph.NodeKind)
		require.NoError(t, snap.VisitOwnedFileNodesContext(ctx, "repo", summaryWirePath, func(n *graph.Node) error {
			nodes[n.ID] = n.Kind
			return nil
		}))
		var rows []summaryOrderRow
		require.NoError(t, snap.VisitProfileAdjacencyContext(ctx, caller.ID, graph.DirectionForward, nil, nil, func(e *graph.Edge, _ [16]byte) error {
			rows = append(rows, summaryOrderRow{e.From, e.To, e.Kind, e.Line})
			return nil
		}))
		wantNodes := map[string]graph.NodeKind{caller.ID: graph.KindFunction, target.ID: graph.KindType}
		if f == full {
			wantNodes[param.ID] = graph.KindParam
			require.Equal(t, wantReturns, rows, "Full snapshot adjacency")
		} else {
			require.Empty(t, rows, "Default snapshot adjacency")
		}
		require.Equal(t, wantNodes, nodes, "file nodes in the %s snapshot", f.profile)
	}

	native := summaryOrderPayload(t, serverForGraph(t, usageWireNativeGraph(facts)), summaryWirePath)
	got := summaryOrderPayload(t, usageWirePilotServer(t, full), summaryWirePath)
	usageWireStripRider(t, got, full)
	require.Equal(t, wantReturns, summaryOrderRows(t, got), "Full pinned summary must render the saved Returns edge")
	delete(native, "etag")
	delete(got, "etag")
	require.Equal(t, native, got, "match the Native wire fields outside the validator and pin rider")
}
