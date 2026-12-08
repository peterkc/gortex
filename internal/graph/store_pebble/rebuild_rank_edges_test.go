package store_pebble

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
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
		var kinds []graph.EdgeKind
		err := snap.VisitProfileAdjacencyContext(ctx, id, dir, nil, nil, func(e *graph.Edge, _ [16]byte) error {
			kinds = append(kinds, e.Kind)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, []graph.EdgeKind{graph.EdgeCalls}, kinds)
	}
	// A decodable row under a different canonical key fails closed.
	wrong := outEdgeKey(kept, edgeIdentity(kept))
	wrong[len(wrong)-1] ^= 1
	raw, err := encodeEdge(kept)
	require.NoError(t, err)
	require.NoError(t, head.db.Set(wrong, raw, pebble.Sync))
	damaged := stageRead(t, head)
	err = damaged.VisitProfileAdjacencyContext(ctx, kept.From, graph.DirectionForward, nil, nil, func(*graph.Edge, [16]byte) error {
		return nil
	})
	require.ErrorContains(t, err, "adjacency edge differs from its key")
}

func TestRebuildRankAdjacencyVisitsCanonicalIdentityAndStopsOnCancel(t *testing.T) {
	_, head, _, _, _, _, _ := relationsStageFixture(t, DefaultProfile)
	// A signed line and an embedded NUL distinguish the exact design bytes
	// from a textual tuple or an insertion-row ordinal.
	e := &graph.Edge{From: "hub", To: "tail\x00id", Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: -2, Origin: graph.OriginASTResolved}
	canonical := append([]byte("hub\x00\x00calls\x00\x00tail\x00\xffid\x00\x00repo/a.go\x00\x00"),
		0x7f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xfe)
	canonical = append(canonical, "ast_resolved\x00\x00"...)
	sum := blake3.Sum256(canonical)
	want := [16]byte(sum[:16])
	for _, line := range []int{-2, 0, 1} {
		e.Line = line
		raw, err := encodeEdge(e)
		require.NoError(t, err)
		require.NoError(t, head.db.Set(outEdgeKey(e, edgeIdentity(e)), raw, pebble.Sync))
	}
	snap := stageRead(t, head)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var work ProfileAdjacencyWork
	err := snap.VisitProfileAdjacencyContext(ctx, "hub", graph.DirectionForward, &work, nil, func(got *graph.Edge, hash [16]byte) error {
		require.Equal(t, -2, got.Line)
		require.Equal(t, want, hash)
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, work.Rows, "cancel before decoding the second physical row")
}
