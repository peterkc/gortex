package store_pebble

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestNameCandidateHydratesPathlessRowsOnlyOnRequest(t *testing.T) {
	b := newBuild(t, FullProfile)
	node := &graph.Node{ID: "external::item", Name: "Item", Kind: graph.KindFunction, Meta: map[string]any{"kind": "external"}}
	b.AddBatch([]*graph.Node{node}, nil)
	require.NoError(t, b.Publish(t.Context()))
	s := snapshot(t, b)
	for _, fullNode := range []bool{false, true} {
		allowed, full, err := s.filterNameCandidate(t.Context(), node, graph.NameSearchFilter{FullNode: fullNode,
			Accept: func(n *graph.Node) bool { return n.Meta["kind"] == "external" },
		})
		require.NoError(t, err)
		require.Equal(t, fullNode, allowed, "only full classification can see payload metadata")
		require.Equal(t, fullNode, full != nil, "only an explicit request hydrates a pathless row")
	}
}
