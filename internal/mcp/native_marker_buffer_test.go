package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

func TestNativeMarkerEditorBufferCustody(t *testing.T) {
	s, byRepo := relationMarkerFixture(t)
	a, b := byRepo["a"][1], byRepo["b"][1]
	root, ok := s.multiIndexer.RepoRoot("a")
	require.True(t, ok)
	s.SetOverlayManager(daemon.NewOverlayManager(time.Minute))
	overlay := func(t *testing.T, path string) (context.Context, *graph.Node) {
		t.Helper()
		session := t.Name()
		require.NoError(t, s.OverlayManager().RegisterWithID(session, ""))
		require.NoError(t, s.OverlayManager().Push(session, daemon.OverlayFile{
			Path: filepath.Join(root, path), Content: "package marker\nfunc BufferOnly() {}\n",
		}, nil))
		ctx, view, err := s.prepareOverlayRequest(WithSessionID(t.Context(), session))
		require.NoError(t, err)
		require.NotNil(t, view)
		node := view.GetNode("a/" + path + "::BufferOnly")
		require.NotNil(t, node)
		require.Nil(t, s.graph.GetNode(node.ID))
		return ctx, node
	}

	t.Run("edited_file_compact_reply", func(t *testing.T) {
		ctx, buffer := overlay(t, "marker.go")
		ctx, pending := captureNativeMarkerReply(ctx, "get_callers")
		req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "get_callers", Arguments: map[string]any{"repo": "*", "compact": true}}}
		ctx = s.withNativeRelationMarker(ctx, req, ResolvedScope{Applied: "workspace"})
		reply, err := s.returnSubGraph(ctx, req, &query.SubGraph{Nodes: []*graph.Node{buffer}})
		require.NoError(t, err)
		require.False(t, reply.IsError)
		before, ok := singleTextContent(reply)
		require.True(t, ok)
		require.Contains(t, before, "BufferOnly")
		after, ok := singleTextContent(pending.finish(ctx, reply))
		require.True(t, ok)
		require.Equal(t, before, after, "an editor row must not borrow the edited file's saved receipt")
	})
	t.Run("new_file_cannot_veto_saved_row", func(t *testing.T) {
		ctx, buffer := overlay(t, "unsaved.go")
		require.True(t, s.nativeGraphMarker(ctx, []*graph.Node{a, buffer}), "a new editor row must not veto a saved row")
		require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{buffer}), "a buffer-only response must not carry the marker")
	})
	t.Run("continuation_and_replay", func(t *testing.T) {
		ctx, buffer := overlay(t, "marker.go")
		req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "search_symbols", Arguments: map[string]any{"query": "BufferOnly", "repo": "*", "limit": 1, "max_bytes": 0}}}
		scope, refusal := s.resolveSearchScope(ctx, req, parseFieldQuery("BufferOnly"))
		require.Nil(t, refusal)
		first, err := s.publishSymbolPage(ctx, req, map[string]any{"query_class": "symbol"}, []*graph.Node{b, buffer}, nil, 2, false, scope, "BufferOnly")
		require.NoError(t, err)
		require.False(t, first.IsError)
		var cursor struct {
			Next string `json:"next_cursor"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolText(first)), &cursor))
		require.NotEmpty(t, cursor.Next)
		req.GetArguments()["cursor"] = cursor.Next
		var replies []string
		for _, phase := range []string{"continuation", "replay"} {
			obs := &nativeMarkerSearchObservation{}
			ctx := context.WithValue(ctx, nativeMarkerSearchObservationKey{}, obs)
			reply, err, handled := s.continueSymbolPage(ctx, req)
			require.NoError(t, err, phase)
			require.True(t, handled, phase)
			require.False(t, reply.IsError, "%s: %s", phase, toolText(reply))
			require.Len(t, obs.nodes, 1, phase)
			require.Equal(t, buffer.ID, obs.nodes[0].ID, phase)
			replies = append(replies, toolText(s.markNativeSymbolJSON(ctx, reply, obs)))
		}
		require.Equal(t, replies[0], replies[1])
		require.Contains(t, replies[1], buffer.ID)
		require.NotContains(t, replies[1], "index_backend", "a cached editor row must not vote from a saved receipt")
	})
	t.Run("covered_path_without_identity_claim", func(t *testing.T) {
		layer := graph.NewOverlayLayer()
		layer.MarkFile(a.FilePath, true)
		require.False(t, layer.OwnsNodeIdentity(a.ID))
		ctx := WithOverlayView(t.Context(), graph.NewOverlaidView(s.graph, layer))
		require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{a}), "a covered file cannot vote from its saved receipt")
	})
	t.Run("identity_claim_without_covered_path", func(t *testing.T) {
		layer := graph.NewOverlayLayer()
		layer.AddNode("a/unsaved.go", a)
		require.False(t, layer.HasFile(a.FilePath))
		require.True(t, layer.OwnsNodeIdentity(a.ID))
		ctx := WithOverlayView(t.Context(), graph.NewOverlaidView(s.graph, layer))
		require.False(t, s.nativeGraphMarker(ctx, []*graph.Node{a}), "an editor-owned identity cannot vote from its saved receipt")
	})
}
