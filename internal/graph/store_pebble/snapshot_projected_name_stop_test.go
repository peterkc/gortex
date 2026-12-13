package store_pebble

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestSnapshotProjectedNameStopMatchesFullVisit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, late string
		want        []string
	}{
		{"owned_first_no_stdlib", "p/", "", []string{"aa00", "aa01"}},
		{"stdlib_first", "p::", "p/", []string{"z00", "z01"}},
		{"unowned_first", "", "p::", []string{"aa00", "aa01"}},
		{"unowned_after_owned", "p/", "", []string{"m00", "m01"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			prefixes := make(map[string]string)
			batch := make([]*graph.Node, 0, 100)
			add := func(base string, prefix string, count int) {
				for i := range count {
					id := fmt.Sprintf("%s%02d", base, i)
					batch = append(batch, &graph.Node{ID: id, Name: "Resolve", Kind: graph.KindFunction})
					prefixes[id] = prefix
				}
			}
			add("aa", tc.first, 20)
			if tc.name == "unowned_after_owned" {
				add("m", "", 5)
			}
			add("z", tc.late, 50)
			b.AddBatch(batch, nil)
			require.NoError(t, b.Publish(t.Context()))
			s := snapshot(t, b)
			reads := trackSnapshotReads(s)
			ids := func(nodes []*graph.Node) []string {
				var out []string
				for _, n := range nodes {
					out = append(out, n.ID)
				}
				return out
			}
			for _, needle := range []string{"re", "resolve"} { // One posting and a multi-posting intersection.
				t.Run(needle, func(t *testing.T) {
					filter := graph.NameSearchFilter{ProjectedID: func(n *graph.Node) string { return prefixes[n.ID] + n.ID }}
					reads.points = nil
					all, err := s.FindNodesByNameContainingFilteredContext(t.Context(), needle, 2, filter)
					require.NoError(t, err)
					require.Equal(t, tc.want, ids(all), "full-visit reference must contain the projected winners")
					fullReads := len(reads.points)
					require.Equal(t, len(batch)+2, fullReads, "full visit reads all matches and hydrates two winners")
					filter.ProjectedIDLowerBound = func(id string) string { return min(id, "p/"+id, "p::"+id) }
					reads.points = nil
					early, err := s.FindNodesByNameContainingFilteredContext(t.Context(), needle, 2, filter)
					require.NoError(t, err)
					require.Equal(t, ids(all), ids(early), "the early stop must not drop a later projected winner")
					require.Less(t, len(reads.points), fullReads, "early stop must avoid point reads")
				})
			}
		})
	}
}

func TestSnapshotProjectedNameStopDoesNotHideEqualityReadError(t *testing.T) {
	b := newBuild(t, FullProfile)
	b.AddBatch([]*graph.Node{
		{ID: "a", Name: "Resolve", Kind: graph.KindFunction},
		{ID: "b", Name: "Resolve", Kind: graph.KindFunction},
	}, nil)
	require.NoError(t, b.Publish(t.Context()))
	s := snapshot(t, b)
	reads := trackSnapshotReads(s)
	fault := errors.New("injected read error at equality bound")
	reads.failPoint, reads.failure = string(keyStrings([]byte{familyNode}, "b")), fault
	// The NUL needle is truncated to empty and scans compact rows. FullNode reads each
	// visited pathless row by ID, so the error is behind the cutoff check.
	rows, err := s.FindNodesByNameContainingFilteredContext(t.Context(), "\x00", 1, graph.NameSearchFilter{
		FullNode:              true,
		ProjectedID:           func(n *graph.Node) string { return n.ID },
		ProjectedIDLowerBound: func(string) string { return "a" },
	})
	require.ErrorIs(t, err, fault, "equality is not proof to stop visiting rows")
	require.Nil(t, rows)
}
