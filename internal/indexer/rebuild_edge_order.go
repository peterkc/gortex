package indexer

import (
	"cmp"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// Canonicalize only contiguous groups emitted from maps with no source order.
// The receipt, contract scan and stamps all consume this same owned edge slice.
// Do not reorder other slots: framework passes also use receipt ordinals.
func canonicalizeRebuildExtractionEdges(file, lang string, edges []*graph.Edge) {
	if lang != "elixir" && lang != "ruby" {
		return
	}
	for start := 0; start < len(edges); {
		group := unorderedRebuildElixirGroup(file, edges[start])
		end := start + 1
		if group.kind != "" {
			for end < len(edges) && unorderedRebuildElixirGroup(file, edges[end]) == group {
				end++
			}
			// Equal logical keys compare equal; keep the first payload and
			// preserve every duplicate. Never use Origin or Meta as a tie-break.
			slices.SortStableFunc(edges[start:end], func(a, b *graph.Edge) int {
				return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(a.Line, b.Line))
			})
		}
		start = end
	}
}

type rebuildElixirEdgeGroup struct {
	kind  graph.EdgeKind
	owner string
	line  int
}

func unorderedRebuildElixirGroup(file string, edge *graph.Edge) rebuildElixirEdgeGroup {
	if edge == nil || edge.FilePath != file {
		return rebuildElixirEdgeGroup{}
	}
	switch edge.Kind {
	case graph.EdgeCalls:
		if callback, _ := edge.Meta["rails_callback"].(string); callback != "" {
			return rebuildElixirEdgeGroup{kind: edge.Kind, owner: file}
		}
		// emitPhoenixPlugBindings ranges the actions of this plug, but the
		// outer plug declaration sequence has source order.
		if plug, _ := edge.Meta["phoenix_plug"].(string); plug != "" && edge.Meta["dispatch_macro"] == "plug" {
			return rebuildElixirEdgeGroup{kind: edge.Kind, owner: edge.To, line: edge.Line}
		}
	case graph.EdgeRendersChild:
		// emitElixirHEExEdges has already selected the first line per child;
		// only the final traversal of one module's component map is unordered.
		if child, _ := edge.Meta["child_name"].(string); child != "" && edge.Meta["flavor"] == "heex" {
			return rebuildElixirEdgeGroup{kind: edge.Kind, owner: edge.From}
		}
	}
	return rebuildElixirEdgeGroup{}
}
