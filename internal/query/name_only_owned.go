package query

import (
	"cmp"
	"context"
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/graph"
)

type ownedPlaceholderReader interface {
	VisitOwnedPlaceholderSites(ctx context.Context, owner string, placeholders []string, visit func(*graph.Edge, *graph.Node, bool) error) error
}

// AttachOwnedNameOnlyCandidates adds the exact candidate count to the Native
// reply and, on opt-in, appends the first NameOnlyCandidateCap projected rows
// in Native order. seed and sg are from the same pinned owner as reader, and
// sg.Edges must already reflect the request's bound-edge filters. admit applies
// the request's scope and test filters to candidate sources. A read failure
// leaves sg unchanged.
func AttachOwnedNameOnlyCandidates(ctx context.Context, reader ownedPlaceholderReader, owner string, seed *graph.Node, sg *SubGraph, include bool, admit func(*graph.Node) bool) error {
	type candidate struct {
		edge *graph.Edge
		from *graph.Node
	}
	var selected []candidate
	total := 0
	err := reader.VisitOwnedPlaceholderSites(ctx, owner, graph.UnresolvedNameCandidateIDs(seed), func(edge *graph.Edge, from *graph.Node, maybeBound bool) error {
		if !admit(from) {
			return nil
		}
		if maybeBound {
			// The site-local seek proved some binding exists, but a binding
			// outside the visible Native reply must not suppress a candidate.
			key := callSiteKeyOf(edge)
			for _, bound := range sg.Edges {
				if err := ctx.Err(); err != nil {
					return err
				}
				if bound != nil && callSiteKeyOf(bound) == key {
					return nil
				}
			}
		}
		total++
		if !include {
			return nil
		}
		// Insert after equal sort keys, like Native's stable sort. The stream
		// already has Native placeholder/row order for those ties.
		i := sort.Search(len(selected), func(i int) bool {
			other := selected[i].edge
			return cmp.Or(cmp.Compare(other.FilePath, edge.FilePath), cmp.Compare(other.Line, edge.Line), cmp.Compare(other.From, edge.From)) > 0
		})
		if i == NameOnlyCandidateCap {
			return nil
		}
		if len(selected) < NameOnlyCandidateCap {
			if selected == nil {
				selected = make([]candidate, 0, NameOnlyCandidateCap)
			}
			selected = append(selected, candidate{})
		}
		copy(selected[i+1:], selected[i:len(selected)-1])
		selected[i] = candidate{edge, from}
		return nil
	})
	if err != nil {
		return err
	}
	sg.NameOnlyCandidates = total
	if len(selected) == 0 {
		return nil
	}
	// The only extra node set is bounded by the selected rows. The reply's
	// existing nodes and edges stay in Native order and are not re-collected.
	sources := make(map[string]*graph.Node)
	for _, c := range selected {
		sources[c.from.ID] = c.from
		sg.Edges = append(sg.Edges, projectNameOnlyEdge(c.edge, seed.ID))
	}
	for _, n := range sg.Nodes {
		delete(sources, n.ID)
	}
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		sg.Nodes = append(sg.Nodes, sources[id])
	}
	sg.TotalNodes = len(sg.Nodes)
	sg.TotalEdges = len(sg.Edges)
	return nil
}
