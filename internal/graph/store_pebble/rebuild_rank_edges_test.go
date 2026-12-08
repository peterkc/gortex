package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildRankCheckedAdjacency(t *testing.T) {
	ctx := t.Context()
	_, head, _, owner, _, _, _ := relationsStageFixture(t, DefaultProfile)
	kept := &graph.Edge{From: owner.ID, To: "rank-peer", Kind: graph.EdgeCalls, FilePath: owner.FilePath, Line: 80}
	dropped := *kept
	dropped.Kind, dropped.Line = graph.EdgeContains, 81
	// Put both physical rows in a private scratch head. The normal writer
	// omits the second row; this deliberately tests the reader's boundary.
	for _, e := range []*graph.Edge{kept, &dropped} {
		id := edgeIdentity(e)
		out := outEdgeKey(e, id)
		raw, err := encodeEdge(e)
		require.NoError(t, err)
		require.NoError(t, head.db.Set(out, raw, pebble.Sync))
		in := append(keyStrings([]byte{familyEdge, edgeIn}, e.To, string(e.Kind)), id[:]...)
		require.NoError(t, head.db.Set(in, raw, pebble.Sync))
	}
	snap := stageRead(t, head)
	for _, dir := range []graph.Direction{graph.DirectionForward, graph.DirectionBackward} {
		id := kept.From
		if dir == graph.DirectionBackward {
			id = kept.To
		}
		rows, err := snap.ReadProfileAdjacencyContext(ctx, []string{id}, dir)
		require.NoError(t, err)
		require.Len(t, rows[id], 1)
		require.Equal(t, graph.EdgeCalls, rows[id][0].Kind)
	}
	// A decodable row under a different canonical key fails closed.
	wrong := outEdgeKey(kept, edgeIdentity(kept))
	wrong[len(wrong)-1] ^= 1
	raw, err := encodeEdge(kept)
	require.NoError(t, err)
	require.NoError(t, head.db.Set(wrong, raw, pebble.Sync))
	damaged := stageRead(t, head)
	rows, err := damaged.ReadProfileAdjacencyContext(ctx, []string{kept.From}, graph.DirectionForward)
	require.ErrorContains(t, err, "adjacency edge differs from its key")
	require.Nil(t, rows)
}
