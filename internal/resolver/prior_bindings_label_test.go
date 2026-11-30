package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Given a prior binding with a confidence label (a semantic confirmation
// sets origin, confidence and label together), when the forward leg carries
// it onto the fresh unresolved edge, then the edge has the binding's label
// with its target, origin, confidence and Meta.
func TestCarriedPriorBindingKeepsItsConfidenceLabel(t *testing.T) {
	r := New(graph.New())
	edge := &graph.Edge{From: "a.go::A", To: graph.UnresolvedMarker + "B", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 8, Confidence: 0.5}
	r.SetPriorBindings(map[string]PriorBinding{
		PriorBindingKey(edge.From, edge.Kind, edge.Line, edge.To): {
			To: "a.go::B", Origin: graph.OriginLSPResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED",
			Meta: map[string]any{"semantic_source": "go-types"},
		},
	})
	frontier := incrementalFileFrontier{pending: []*graph.Edge{edge}, outgoingPending: 1}
	carried := r.carryPriorBindingsLocked(&frontier, &ResolveStats{})
	require.Equal(t, []*graph.Edge{edge}, carried)
	require.Equal(t, "a.go::B", edge.To)
	require.Equal(t, graph.OriginLSPResolved, edge.Origin)
	require.Equal(t, 1.0, edge.Confidence)
	require.Equal(t, "EXTRACTED", edge.ConfidenceLabel)
	require.Equal(t, "go-types", edge.Meta["semantic_source"])
}
