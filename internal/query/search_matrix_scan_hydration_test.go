package query

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestProjectedSubstringDoesNotHydratePathlessNonModuleScanRow(t *testing.T) {
	node := &graph.Node{ID: "ext::Needle", Name: "Needle", Kind: graph.KindFunction}
	probe := &projectedSubstringReadProbe{Graph: newSubstringGraph(node), keys: []graph.NodeSearchKey{
		{ID: node.ID, Name: node.Name, Kind: node.Kind},
	}}
	options := QueryOptions{SearchProjectedID: func(n *graph.Node) string { return "repo/" + n.ID }}
	got, err := NewEngine(probe).scanSubstringCandidatesScoped(t.Context(), "Needle", "needle", 1, options)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Empty(t, probe.points, "only pathless modules need a full node during the scan")
}
