package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMCPCommunities(t *testing.T) {
	const want = `{"data":{"cause":"analysis_cache_deferred","family":"analysis_cache"},"error_code":"unsupported","freshness":{"pending":["contracts","derived","search"],"stage":"relations"},"message":"community analysis is unavailable on pinned rebuild snapshots: unsupported operation"}`
	const decoy = "native-cache-decoy"
	badScope := map[string]any{"scope": "missing-scope"}
	for _, tc := range []struct {
		name     string
		deferred []string
	}{
		{name: "default"},
		{name: "mixed", deferred: []string{"python"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stageRebuildProfile(t, store_pebble.DefaultProfile, 5, store_pebble.StageFileGraph, tc.deferred)
			f.publish(t, f.outlineRelations)
			snap := f.head.OpenSnapshot()
			t.Cleanup(func() { require.NoError(t, snap.Close()) })
			err := snap.RequireRelationCoverageContext(t.Context(), nil, nil)
			if len(tc.deferred) == 0 {
				require.NoError(t, err)
			} else {
				var links *store_pebble.ErrLinksNotAvailable
				require.ErrorAs(t, err, &links)
				require.Equal(t, tc.deferred, links.Languages)
			}

			srv := rebuildFixtureServer(t, f, nil)
			setCommunitiesForTest(srv, []analysis.Community{{ID: decoy, Label: decoy, Members: []string{"seed"}, Files: []string{"repo/src/a.go"}, Size: 1}})
			native := rebuildWireText(t, callToolFrame(t, srv, WithSessionID(t.Context(), "native-control"), "get_communities", nil), false)
			require.Contains(t, native, `"id":"`+decoy+`"`, "native cache must be ready and visible without a pin")

			srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
				return RebuildSnapshotPin{Snapshot: f.head.OpenSnapshot(), Release: func() {}, RepoPrefix: "repo"}, nil
			}
			t.Run("get_communities", func(t *testing.T) {
				got := rebuildWireText(t, callToolFrame(t, srv, WithSessionID(t.Context(), t.Name()), "get_communities", nil), true)
				require.Equal(t, want, got)
			})
			t.Run("analyze", func(t *testing.T) {
				args := map[string]any{"kind": "communities", "id": decoy}
				got := rebuildWireText(t, callToolFrame(t, srv, WithSessionID(t.Context(), t.Name()), "analyze", args), true)
				require.Equal(t, want, got)
			})
			t.Run("invalid_scope", func(t *testing.T) {
				got := rebuildWireJSONContext(t, WithSessionID(t.Context(), t.Name()), srv, "get_communities", badScope, true)
				require.Equal(t, "invalid_argument", got["error_code"])
				require.Contains(t, got["message"], `unknown scope "missing-scope"`)
			})
		})
	}
	t.Run("not_published", func(t *testing.T) {
		f := &rebuildProfileFixture{path: filepath.Join(t.TempDir(), "empty"), profile: store_pebble.DefaultProfile}
		f.reopen(t)
		srv := rebuildFixtureServer(t, f, f.pin)
		got := rebuildWireText(t, callToolFrame(t, srv, WithSessionID(t.Context(), t.Name()), "get_communities", badScope), true)
		require.Equal(t, `{"error_code":"not_published","message":"no head has been published"}`, got)
	})
}
