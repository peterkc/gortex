package mcp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMCPBudgetGCXNegotiatesTOON(t *testing.T) {
	// Marker 6 uses the long path in both the declaration ID and file_path.
	file := "repo/src/" + strings.Repeat("budget", 32) + ".go"
	id := file + "::Read"
	f := stageRebuildProfileAtPath(t, store_pebble.DefaultProfile, 6, store_pebble.StageSearch, nil, file)
	srv := rebuildFixtureServer(t, f, nil)
	bindRebuildCountFixture(srv, f, "")
	ctx := t.Context()
	args := map[string]any{"id": id, "detail": "brief", "format": "gcx", "max_bytes": 0}
	const rider = "stage=search pending=[] index.profile=default\n"
	const minimal = `{"_truncated_by_budget":true,"freshness":{"pending":[],"stage":"search"},"index":{"profile":"default"}}`

	full := rebuildWireText(t, callToolFrame(t, srv, ctx, "get_symbol", args), false)
	leaf, ok := strings.CutPrefix(full, rider)
	require.True(t, ok, "missing pinned freshness rider: %q", full)
	require.Contains(t, leaf, "file_path: "+file+"\n", "GCX request without an encoder must emit TOON")
	var brief map[string]any
	require.NoError(t, toon.Unmarshal([]byte(leaf), &brief))
	require.Equal(t, id, brief["id"])
	require.Equal(t, file, brief["file_path"])

	// The scalar-only leaf fits exactly, but the rider pushes it over.
	cap := len(leaf)
	require.GreaterOrEqual(t, cap, len(minimal))
	require.Greater(t, len(full), cap)
	args["max_bytes"] = cap
	got := rebuildWireText(t, callToolFrame(t, srv, ctx, "get_symbol", args), false)
	require.Equal(t, minimal, got, "an over-cap TOON leaf must not be cut as plain text")
}
