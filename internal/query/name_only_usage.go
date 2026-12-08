package query

import (
	"cmp"
	"context"
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/graph"
)

// FindOwnedUsageNameOnlyCandidates counts the pinned owner's name-only sites.
// With include, it returns the capped projected rows in Native append order
// and their unique source nodes in ID order. The reader yields Native's first
// placeholder row for each site. admit applies the request's source filters.
// bound must replay the same logical usage rows (including expanded sites),
// after tier, speculative and suppression filters, before later usage filters.
// The inputs must share a checked snapshot. Any read error discards the result.
func FindOwnedUsageNameOnlyCandidates(ctx context.Context, reader ownedPlaceholderReader, owner string, seed *graph.Node, include bool, admit func(*graph.Node) (bool, error), bound func(func(*graph.Edge, *graph.Node) error) error) (NameOnlyCandidates, error) {
	type candidate struct {
		edge *graph.Edge
		from *graph.Node
	}
	const window = 256
	batch := make([]candidate, 0, window)
	unbound := make(map[callSiteKey]struct{}, window)
	var out NameOnlyCandidates
	var selected []candidate
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		// maybeBound only detects a primary storage row, not a site expanded
		// from another line. Check every candidate against the logical rows.
		// Finish the replay even if all keys match, to surface late read errors.
		if err := bound(func(edge *graph.Edge, _ *graph.Node) error {
			delete(unbound, callSiteKeyOf(edge))
			return ctx.Err()
		}); err != nil {
			return err
		}
		for _, c := range batch {
			if _, ok := unbound[callSiteKeyOf(c.edge)]; !ok {
				continue
			}
			out.Total++
			if !include {
				continue
			}
			// Insert after ties to preserve Native placeholder/row order.
			i := sort.Search(len(selected), func(i int) bool {
				e, other := c.edge, selected[i].edge
				return cmp.Or(cmp.Compare(other.FilePath, e.FilePath), cmp.Compare(other.Line, e.Line), cmp.Compare(other.From, e.From)) > 0
			})
			if i == NameOnlyCandidateCap {
				continue
			}
			if len(selected) < NameOnlyCandidateCap {
				if selected == nil {
					selected = make([]candidate, 0, NameOnlyCandidateCap)
				}
				selected = append(selected, candidate{})
			}
			copy(selected[i+1:], selected[i:len(selected)-1])
			selected[i] = c
		}
		clear(batch)
		batch = batch[:0]
		clear(unbound)
		return nil
	}
	err := reader.VisitOwnedPlaceholderSites(ctx, owner, graph.UnresolvedNameCandidateIDs(seed), func(edge *graph.Edge, from *graph.Node, _ bool) error {
		ok, err := admit(from)
		if err != nil || !ok {
			return err
		}
		batch = append(batch, candidate{edge, from})
		unbound[callSiteKeyOf(edge)] = struct{}{}
		if len(batch) == window {
			return flush()
		}
		return nil
	})
	if err != nil {
		return NameOnlyCandidates{}, err
	}
	if err := flush(); err != nil {
		return NameOnlyCandidates{}, err
	}
	if err := ctx.Err(); err != nil {
		return NameOnlyCandidates{}, err
	}
	if len(selected) == 0 {
		return out, nil
	}
	sources := make(map[string]*graph.Node)
	for _, c := range selected {
		out.Edges = append(out.Edges, projectNameOnlyEdge(c.edge, seed.ID))
		sources[c.from.ID] = c.from
	}
	for _, source := range sources {
		out.Nodes = append(out.Nodes, source)
	}
	slices.SortFunc(out.Nodes, func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}
