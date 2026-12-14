package store_pebble

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestSnapshotProjectedNameSelectionBranches(t *testing.T) {
	b := newBuild(t, FullProfile)
	b.AddBatch([]*graph.Node{
		{ID: "a", Name: "Resolve", Kind: graph.KindFunction, FilePath: "a.go"},
		{ID: "b", Name: "Resolve", Kind: graph.KindFunction, FilePath: "b.go"},
		{ID: "c", Name: "Resolve", Kind: graph.KindFunction, FilePath: "c.go"},
	}, nil)
	require.NoError(t, b.Publish(t.Context()))
	s := snapshot(t, b)
	project := func(n *graph.Node) string {
		return map[string]string{"a": "c", "b": "a", "c": "b"}[n.ID]
	}
	ids := func(rows []*graph.Node) []string {
		out := make([]string, 0, len(rows))
		for _, n := range rows {
			out = append(out, n.ID)
		}
		return out
	}
	t.Run("full visit without bound", func(t *testing.T) {
		require.NotPanics(t, func() {
			rows, err := s.FindNodesByNameContainingFilteredContext(t.Context(), "Resolve", 2, graph.NameSearchFilter{ProjectedID: project})
			require.NoError(t, err)
			require.Equal(t, []string{"b", "c"}, ids(rows), "projected result order")
		})
	})
	t.Run("unlimited lookup", func(t *testing.T) {
		require.NotPanics(t, func() {
			rows, err := s.FindNodesByNameContainingFilteredContext(t.Context(), "Resolve", 0, graph.NameSearchFilter{
				ProjectedID:           project,
				ProjectedIDLowerBound: func(id string) string { return id },
			})
			require.NoError(t, err)
			require.Equal(t, []string{"a", "b", "c"}, ids(rows), "unlimited lookup must not use a zero-length heap")
		})
	})
	t.Run("bounded lookup with empty heap", func(t *testing.T) {
		require.NotPanics(t, func() {
			rows, err := s.FindNodesByNameContainingFilteredContext(t.Context(), "Resolve", 2, graph.NameSearchFilter{
				ProjectedID:           project,
				ProjectedIDLowerBound: func(string) string { return "" },
			})
			require.NoError(t, err)
			require.Equal(t, []string{"b", "c"}, ids(rows), "a cutoff must first accumulate enough candidates")
		})
	})
	t.Run("pathful folded candidates", func(t *testing.T) {
		reads := trackSnapshotReads(s)
		rows, _, err := s.FindFoldedNameCandidatesContext(t.Context(), "Resolve", 1, graph.NameSearchFilter{FullNode: true})
		require.NoError(t, err)
		require.Equal(t, []string{"a"}, ids(rows))
		require.Len(t, reads.points, 4, "read three gram candidates and hydrate only the retained pathful candidate")
	})
}
