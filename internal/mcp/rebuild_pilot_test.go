package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/query"
)

// Read the offline publication ID and digest without the snapshot accessor
// used by the pilot. Callers have finished publishing before this read.
func readPilotPublicationSidecar(t *testing.T, headDir string) (id, digest string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(headDir, "publication-id"))
	require.NoError(t, err)
	lines := strings.Split(string(raw), "\n")
	require.Len(t, lines, 3)
	require.Regexp(t, `^[0-9a-f]{32}$`, lines[0])
	require.Regexp(t, `^[0-9a-f]{64}$`, lines[1])
	require.Empty(t, lines[2])
	return lines[0], lines[1]
}

func TestRebuildMVPPilotSymbolModesRefuse(t *testing.T) {
	f := stageRebuildProfile(t, store_pebble.DefaultProfile, 1, store_pebble.StageSearch, nil)
	srv := rebuildFixtureServer(t, f, nil)
	wantHead, _ := readPilotPublicationSidecar(t, f.path)
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(root, alias))
	opens, releases := 0, 0
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opens++
		return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID(), Release: func() { releases++ }, RepoPrefix: "repo", CheckoutRoot: root}).WithPilotAdmission(), nil
	}
	tests := []struct {
		name, tool, leaf string
		args             map[string]any
	}{
		{"default", "get_symbol", "get_symbol", map[string]any{"id": "seed"}},
		{"brief", "get_symbol", "get_symbol", map[string]any{"id": "seed", "detail": "brief"}},
		{"full", "get_symbol", "get_symbol", map[string]any{"id": "seed", "detail": "full"}},
		{"compat", "read", "get_symbol", map[string]any{"operation": "symbol_metadata_compat", "target": map[string]any{"symbol": "seed"}}},
		{"source", "read", "get_symbol_source", map[string]any{"operation": "source", "target": map[string]any{"symbol": "seed"}}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			ctx := WithSessionCWD(WithSessionID(t.Context(), "mvp-pilot-"+c.name), alias)
			if c.tool == "read" {
				srv.NoteSessionToolPolicy("mvp-pilot-"+c.name, FacadeSurfaceVersion, "hide")
			}
			frame := callToolFrame(t, srv, ctx, c.tool, c.args)
			var reply struct {
				Result struct {
					IsError bool `json:"isError"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal([]byte(frame), &reply))
			require.True(t, reply.Result.IsError, "pilot symbol route must refuse: %s", frame)
			body := rebuildWireText(t, frame, true)
			var obj map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &obj))
			require.Equal(t, "unsupported", obj["error_code"])
			require.Contains(t, obj["message"], c.leaf+" on the pilot pin")
			require.NotContains(t, obj, "id")
			require.Equal(t, map[string]any{"stage": "search", "pending": []any{}, "head_id": wantHead}, obj["freshness"])
		})
	}
	require.Equal(t, len(tests), opens)
	require.Equal(t, opens, releases)

	// The owner still marks a selected route when it cannot open the pin.
	// Full metadata must not fall through to the independently seeded SQLite.
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{}).WithPilotAdmission(), store_pebble.ErrNotPublished
	}
	frame := callToolFrame(t, srv, t.Context(), "get_symbol", map[string]any{"id": "seed", "detail": "full"})
	require.Contains(t, frame, `"isError":true`, "a failed selected pin must not reach Native")
	body := rebuildWireText(t, frame, true)
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &obj))
	require.Equal(t, "not_published", obj["error_code"])
	require.NotContains(t, obj, "id")

	t.Run("compat_stays_hidden_without_mark", func(t *testing.T) {
		const sid = "mvp-pilot-compat-native"
		srv.NoteSessionToolPolicy(sid, FacadeSurfaceVersion, "hide")
		ctx := WithSessionID(t.Context(), sid)
		args := map[string]any{"operation": "symbol_metadata_compat", "target": map[string]any{"symbol": "seed"}}
		srv.pinRebuildSnapshot = nil
		want := rebuildWireText(t, callToolFrame(t, srv, ctx, "read", args), true)
		var refusal map[string]any
		require.NoError(t, json.Unmarshal([]byte(want), &refusal))
		require.Equal(t, "invalid_argument", refusal["error_code"])
		require.Contains(t, refusal["message"], "unknown read operation")
		require.NotContains(t, facadeCanonicalOperationNames("read"), "symbol_metadata_compat")
		srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
			return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot()}, nil
		}
		got := rebuildWireText(t, callToolFrame(t, srv, ctx, "read", args), true)
		require.JSONEq(t, want, got, "an unmarked snapshot must not enable the compatibility operation")
	})

	t.Run("compat_rejects_malformed_target", func(t *testing.T) {
		const sid = "mvp-pilot-compat-malformed"
		srv.NoteSessionToolPolicy(sid, FacadeSurfaceVersion, "hide")
		ctx := WithSessionID(t.Context(), sid)
		srv.pinRebuildAllowsPilot = true
		srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
			return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
		}
		args := map[string]any{"operation": "symbol_metadata_compat", "target": map[string]any{"symbol": "seed", "file": "main.go"}}
		body := rebuildWireText(t, callToolFrame(t, srv, ctx, "read", args), true)
		var refusal map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &refusal))
		require.Equal(t, "invalid_argument", refusal["error_code"])
		require.Contains(t, refusal["message"], "target must contain exactly one selector")
	})
}

func TestRebuildMVPPilotHeadFollowsLease(t *testing.T) {
	const file = "src/a.go"
	old := stageRebuildProfileAtPath(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil, file)
	next := stageRebuildProfileAtPath(t, store_pebble.DefaultProfile, 1, store_pebble.StageManifest, nil, file)
	sidecar := filepath.Join(next.path, "publication-id")
	oldID, oldDigest := readPilotPublicationSidecar(t, old.path)
	nextID, nextDigest := readPilotPublicationSidecar(t, next.path)
	require.Equal(t, oldDigest, nextDigest, "independent publications have the same witness bytes")
	require.NotEqual(t, oldID, nextID, "publication identity is not content identity")

	srv := rebuildFixtureServer(t, old, nil)
	selected := old
	opens, releases := 0, 0
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		opens++
		snap := selected.head.OpenSnapshotWithPublicationID()
		// Switch the selected head before the first reply is rendered.
		selected = next
		return (RebuildSnapshotPin{Snapshot: snap, Release: func() { releases++ }, RepoPrefix: "repo"}).WithPilotAdmission(), nil
	}
	checkFiles := func(t *testing.T, wantID string) {
		t.Helper()
		before := opens
		ctx := WithSessionID(t.Context(), t.Name())
		args := map[string]any{"query": "a.go", "format": "json", "max_bytes": 0}
		got := rebuildWireJSONContext(t, ctx, srv, "find_files", args, false)
		requireRebuildFiles(t, got, []string{"repo/" + file}, map[string]any{
			"stage": "manifest", "pending": []any{"file_graph", "relations", "contracts", "derived", "search"},
			"complete": false, "head_id": wantID,
		})
		require.Equal(t, before+1, opens, "each request opens one lease")
		require.Equal(t, opens, releases, "the request releases the selected lease")
	}
	checkFiles(t, oldID)
	checkFiles(t, nextID)
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(next.path, alias))
	next.path = alias
	next.reopen(t)
	checkFiles(t, nextID)

	// Change the sidecar only between requests; the checked witness remains valid.
	t.Run("legacy_without_sidecar", func(t *testing.T) {
		require.NoError(t, os.Remove(sidecar))
		checkFiles(t, "unavailable")
	})
	t.Run("sidecar_for_different_witness", func(t *testing.T) {
		wrongDigest := strings.Repeat("a", 64)
		require.NotEqual(t, nextDigest, wrongDigest)
		require.NoError(t, os.WriteFile(sidecar, []byte(nextID+"\n"+wrongDigest+"\n"), 0o600))
		checkFiles(t, "unavailable")
		refusal := rebuildWireJSON(t, srv, "get_symbol", map[string]any{"id": "seed"}, true)
		require.Equal(t, "unsupported", refusal["error_code"])
		require.Equal(t, map[string]any{
			"stage": "manifest", "pending": []any{"file_graph", "relations", "contracts", "derived", "search"},
			"head_id": "unavailable",
		}, refusal["freshness"])
	})
}

func TestRebuildMVPScopesIntersectExactLease(t *testing.T) {
	r := &rebuildRead{checkout: RebuildSnapshotPin{RepoPrefix: "repo", WorkspaceID: "work", ProjectID: "nested"}}
	owner := query.QueryOptions{RepoAllow: map[string]bool{"repo": true}}
	aliasAndSibling := query.QueryOptions{RepoAllow: map[string]bool{"alias": true, "repo/sibling": true, "": true}}
	require.True(t, r.allowsScopes(owner, query.QueryOptions{WorkspaceID: "work", ProjectID: "nested"}, true))
	require.False(t, r.allowsScopes(aliasAndSibling, owner, true))
	require.False(t, r.allowsScopes(owner, aliasAndSibling, true), "a request cannot widen the bound session")
	require.False(t, r.allowsScopes(owner, query.QueryOptions{ProjectID: "elsewhere"}, true))
	require.True(t, r.allowsScopes(owner, aliasAndSibling, false))

	r.checkout.RepoPrefix = ""
	require.True(t, r.allowsScopes(aliasAndSibling, query.QueryOptions{}, false))
	require.False(t, r.allowsScopes(owner, query.QueryOptions{}, false))
}

func TestRebuildMVPPilotHeadFormats(t *testing.T) {
	head := strings.Repeat("a", 32)
	read := &rebuildRead{headID: head, witness: store_pebble.Witness{Stage: store_pebble.StageSearch, Profile: store_pebble.DefaultProfile}}
	for _, tc := range []struct{ name, format, in, want string }{
		{"compact", "text", "returned row\n", "stage=search pending=[] head_id=" + head + " index.profile=default\n"},
		{"gcx", "gcx", "GCX1 tool=find_files fields=path\nrow.ts\n", "head_id=" + head},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := makeReq("find_files", map[string]any{"max_bytes": 0, "format": tc.format})
			res := read.decorate(req, mcp.NewToolResultText(tc.in), true, false, "")
			require.Contains(t, toolResultText(res), tc.want, "text rider must use the same head identity as JSON")
		})
	}

	want := `{"_truncated_by_budget":true,"freshness":{"head_id":"` + head + `","pending":[],"stage":"search"},"index":{"profile":"default"}}`
	res := read.decorate(makeReq("find_files", map[string]any{"max_bytes": len(want), "format": "dot"}), mcp.NewToolResultText(strings.Repeat("row\n", 100)), true, false, "")
	require.Equal(t, want, toolResultText(res), "the minimal fallback keeps the pilot head identity")
}
