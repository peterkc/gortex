package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestNativeLiteralMarkerFollowsFinalHits(t *testing.T) {
	const term = "qvornexwidget"
	const shadow = "package marker\nfunc Shadow() {\n\tprintln(\"qvornexwidget saved shadow\")\n}\n"
	const keep = "package marker\nfunc Keep() {\n\tprintln(\"qvornexwidget saved keep\")\n}\n"
	const buffer = "package marker\nfunc Shadow() {\n\tprintln(\"qvornexwidget editor shadow\")\n}\n"
	const cleared = "package marker\nfunc Keep() {}\n"
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(root, "shadow.go"), []byte(shadow), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep.go"), []byte(keep), 0o644))
	s, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a"})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	seedNativeMarkerCheckout(t, store.Catalog(), root, "a")
	s.SetMaterializer(&graphview.Materializer{Store: store, Catalog: store.Catalog()})
	s.hasRebuildSearchSelection = func() bool { return true }
	s.isRebuildSearchSelected = func(candidate string) bool { return candidate == root }
	s.overlays = daemon.NewOverlayManager(time.Hour)
	const session = "literal-final-hits"
	require.NoError(t, s.overlays.RegisterWithID(session, ""))

	search := func(t *testing.T) (context.Context, *nativeMarkerReply, *mcplib.CallToolResult, []enrichedTextMatch) {
		t.Helper()
		ctx := prepareExploreSourceLiteralOverlayContext(t, s, session)
		ctx, pending := captureNativeMarkerReply(ctx, "search_symbols")
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"query": term, "repo": "*", "max_bytes": 0}
		result, err := s.handleSearchSymbols(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.False(t, result.IsError, "%+v", result.Content)
		body, ok := singleTextContent(result)
		require.True(t, ok)
		require.NotContains(t, body, `"index_backend"`, "only the final reply gets marked")
		var out struct {
			Results        []json.RawMessage
			Total          int
			ContentMatches *searchSymbolsContentFallbackSection `json:"content_matches"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &out))
		require.Zero(t, out.Total)
		require.Empty(t, out.Results, "only content hits can vote in this fixture")
		require.NotNil(t, out.ContentMatches)
		require.Len(t, out.ContentMatches.Matches, out.ContentMatches.Count)
		return ctx, pending, result, out.ContentMatches.Matches
	}
	finish := func(t *testing.T, ctx context.Context, pending *nativeMarkerReply, result *mcplib.CallToolResult, marked bool) {
		t.Helper()
		before, ok := singleTextContent(result)
		require.True(t, ok)
		want := before
		if marked {
			want = before[:len(before)-1] + `,"index_backend":"native"}`
		}
		meta, err := json.Marshal(result.Meta)
		require.NoError(t, err)
		structured := result.StructuredContent != nil
		result = pending.finish(ctx, result)
		after, ok := singleTextContent(result)
		require.True(t, ok)
		require.Equal(t, want, after, "literal marker must describe only the saved hits in the final reply")
		gotMeta, err := json.Marshal(result.Meta)
		require.NoError(t, err)
		require.Equal(t, meta, gotMeta)
		if structured {
			wire, err := json.Marshal(result.StructuredContent)
			require.NoError(t, err)
			require.JSONEq(t, want, string(wire))
		}
	}
	// Exercise the existing final marker boundary with a fitted reply. The
	// current generic budget trims top-level lists, not these nested hits.
	withFinalHits := func(t *testing.T, result *mcplib.CallToolResult, hits []enrichedTextMatch) *mcplib.CallToolResult {
		t.Helper()
		body, ok := singleTextContent(result)
		require.True(t, ok)
		var out map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(body), &out))
		var section searchSymbolsContentFallbackSection
		require.NoError(t, json.Unmarshal(out["content_matches"], &section))
		section.Matches, section.Count = hits, len(hits)
		sectionJSON, err := json.Marshal(section)
		require.NoError(t, err)
		out["content_matches"] = sectionJSON
		fitted, err := mcplib.NewToolResultJSON(out)
		require.NoError(t, err)
		fitted.Meta = result.Meta
		return fitted
	}

	savedKeep := enrichedTextMatch{Path: "a/keep.go", Line: 3, Text: "\t" + `println("qvornexwidget saved keep")`, SymbolID: "a/keep.go::Keep", SymbolName: "Keep"}
	savedShadow := enrichedTextMatch{Path: "a/shadow.go", Line: 3, Text: "\t" + `println("qvornexwidget saved shadow")`, SymbolID: "a/shadow.go::Shadow", SymbolName: "Shadow"}
	bufferShadow := savedShadow
	bufferShadow.Text = "\t" + `println("qvornexwidget editor shadow")`
	t.Run("saved_only", func(t *testing.T) {
		ctx, pending, result, hits := search(t)
		require.Equal(t, []enrichedTextMatch{savedKeep, savedShadow}, hits)
		finish(t, ctx, pending, result, true)
	})
	t.Run("replaced_final_row", func(t *testing.T) {
		ctx, pending, result, _ := search(t)
		// The final row has the same path, line and symbol as the saved hit,
		// but it is not the saved occurrence that was observed.
		finish(t, ctx, pending, withFinalHits(t, result, []enrichedTextMatch{bufferShadow}), false)
	})
	pushExploreSourceLiteralOverlay(t, s, session, "shadow.go", buffer, false)
	t.Run("mixed", func(t *testing.T) {
		ctx, pending, result, hits := search(t)
		require.Equal(t, []enrichedTextMatch{bufferShadow, savedKeep}, hits)
		finish(t, ctx, pending, result, true)
	})
	t.Run("saved_hit_dropped_after_search", func(t *testing.T) {
		ctx, pending, result, hits := search(t)
		require.Equal(t, []enrichedTextMatch{bufferShadow, savedKeep}, hits)
		finish(t, ctx, pending, withFinalHits(t, result, hits[:1]), false)
	})
	pushExploreSourceLiteralOverlay(t, s, session, "keep.go", cleared, false)
	t.Run("same_line_buffer_only", func(t *testing.T) {
		ctx, pending, result, hits := search(t)
		require.Equal(t, []enrichedTextMatch{bufferShadow}, hits)
		finish(t, ctx, pending, result, false)
	})
}
