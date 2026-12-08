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
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_AUTOINDEX", "0")
	facts := summaryWireFacts()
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
			if tc.tool == "read" {
				ctx = WithSessionID(ctx, sid)
			}
			want := usageWirePayload(t, native, ctx, tc.tool, tc.args, 0)
			require.Equal(t, json.RawMessage("2"), want["total_nodes"])
			require.Equal(t, json.RawMessage("1"), want["total_edges"])
			selected = full
			got := usageWirePayload(t, marked, ctx, tc.tool, tc.args, 0)
			usageWireStripRider(t, got, full)
			delete(want, "etag") // R3 deliberately gives the pin a different validator.
			delete(got, "etag")
			require.Equal(t, want, got, "match the Native wire fields outside the validator and pin rider")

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
