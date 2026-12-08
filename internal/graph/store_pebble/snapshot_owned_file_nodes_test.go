package store_pebble

import (
	"errors"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestSnapshotVisitOwnedFileNodesIdentityAndLatePointError(t *testing.T) {
	const owner, path = "repo", "repo/a.go"
	for _, tc := range []struct {
		name, value, nodeOwner, nodePath, want string
	}{
		{"empty_payload", "", owner, path, "file index identity differs from its key"},
		{"mismatched_payload", "a", owner, path, "file index identity differs from its key"},
		{"missing_node", "z", owner, path, "file index identity differs from its node"},
		{"different_owner", "z", "other", path, "file index identity differs from its node"},
		{"different_file", "z", owner, "repo/other.go", "file index identity differs from its node"},
		{"point_failure", "z", owner, path, "injected late file-node read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			nodes := []*graph.Node{{ID: "a", Kind: graph.KindFunction, FilePath: path, RepoPrefix: owner}}
			if tc.name != "missing_node" {
				nodes = append(nodes, &graph.Node{ID: "z", Kind: graph.KindFunction, FilePath: tc.nodePath, RepoPrefix: tc.nodeOwner})
			}
			b.AddBatch(nodes, nil)
			require.NoError(t, b.Publish(t.Context()))
			require.NoError(t, b.db.Set(keyStrings([]byte{familyFile}, owner, path, "z"), []byte(tc.value), pebble.Sync))
			s := snapshot(t, b)
			if tc.name == "point_failure" {
				reads := trackSnapshotReads(s)
				reads.failPoint = string(keyStrings([]byte{familyNode}, "z"))
				reads.failure = errors.New(tc.want)
			}
			var visited []string
			err := s.VisitOwnedFileNodesContext(t.Context(), owner, path, func(n *graph.Node) error {
				visited = append(visited, n.ID)
				return nil
			})
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, []string{"a"}, visited, "the late failure must never yield a wrong row")
		})
	}
}
