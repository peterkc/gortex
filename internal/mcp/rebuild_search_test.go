package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestRebuildPilotSelectionPrecedesNativePage(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	gitInitWorktreeRepo(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "probe.go"), []byte("package lib\n\nfunc FixtureCursorAlpha() {}\nfunc FixtureCursorBeta() {}\n"), 0o600))
	srv, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a"})
	backend := newOrderedBackend()
	backend.put("FixtureCursor", "a/probe.go::FixtureCursorAlpha", "a/probe.go::FixtureCursorBeta")
	srv.engine.SetSearch(backend)
	var selected bool
	srv.pinRebuildSearch = func(_ context.Context, checkout string) (RebuildSnapshotPin, error) {
		if checkout == root && selected {
			return (RebuildSnapshotPin{CheckoutRoot: root}).WithPilotAdmission(), store_pebble.ErrNotPublished
		}
		return RebuildSnapshotPin{}, nil
	}
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	args := map[string]any{"query": "FixtureCursor", "repo": "a", "limit": 1, "assist": "off", "format": "json"}
	search := func(args map[string]any) string { return callToolFrame(t, srv, ctx, "search_symbols", args) }
	var first struct {
		NextCursor string `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, search(args), false)), &first))
	require.NotEmpty(t, first.NextCursor)
	cursor := map[string]any{"query": "FixtureCursor", "repo": "a", "limit": 1, "assist": "off", "format": "json", "cursor": first.NextCursor}
	second := rebuildWireText(t, search(cursor), false)
	require.Contains(t, second, "FixtureCursorBeta")
	require.Equal(t, second, rebuildWireText(t, search(cursor), false))
	selected = true
	for _, tc := range []struct {
		name string
		args map[string]any
	}{{"lookup", args}, {"cursor", cursor}} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, search(tc.args), true)), &body))
			require.Equal(t, "not_published", body["error_code"])
			require.NotContains(t, body, "results")
		})
	}
}
