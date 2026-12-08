package store_pebble

import (
	"bytes"
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// VisitOwnedPlaceholderSites streams the first call/reference row for each site
// on the given ordered name-placeholder targets. The caller must already have
// pinned a checked relations snapshot. maybeBound is true if the site also has
// a non-placeholder destination; only the caller can tell if it is visible.
func (s *Snapshot) VisitOwnedPlaceholderSites(ctx context.Context, owner string, placeholders []string, visit func(edge *graph.Edge, from *graph.Node, maybeBound bool) error) error {
	for rank, placeholder := range placeholders {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !graph.IsUnresolvedTarget(placeholder) {
			return invalid("name-only target is not a placeholder")
		}
		if s.profile != FullProfile {
			off, err := point(s, countKey("off incoming owner", placeholder, owner), decodeCount)
			if err != nil {
				return err
			}
			if off > 0 {
				return groupOffError{localNodeGroup, s.profile}
			}
		}
		prefix := keyStrings([]byte{familyEdge, edgeInRepo}, placeholder, owner)
		if err := scan(ctx, s, prefix, func(key, raw []byte) (bool, error) {
			e, err := decodeEdge(raw)
			if err != nil {
				return false, err
			}
			id := edgeIdentity(e)
			if e.To != placeholder || !bytes.HasPrefix(key, prefix) || !bytes.Equal(key[len(prefix):], id[:]) {
				return false, invalid("name-only owner index differs from its edge")
			}
			if e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeReferences {
				return true, nil
			}
			from, err := s.GetNodeContext(ctx, e.From)
			if err != nil {
				return false, err
			}
			if from == nil || from.ID != e.From || from.RepoPrefix != owner {
				return false, invalid("name-only edge source differs from its owner")
			}
			first, maybeBound, err := s.ownedPlaceholderAtSite(ctx, e, id, raw, owner, placeholders, rank)
			if err != nil {
				return false, err
			}
			if !first {
				return true, nil
			}
			return true, visit(e, from, maybeBound)
		}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// The native collector breaks site ties by placeholder order, then the incoming
// index order. The primary outgoing site seek proves the same winner without
// remembering the sites we saw in earlier placeholder buckets.
func (s *Snapshot) ownedPlaceholderAtSite(ctx context.Context, e *graph.Edge, id [16]byte, raw []byte, owner string, placeholders []string, rank int) (first, maybeBound bool, err error) {
	prefix := appendKeyLine(keyStrings([]byte{familyEdge, edgeOut}, e.From), e.Line)
	found := false
	first = true
	err = scan(ctx, s, prefix, func(key, value []byte) (bool, error) {
		other, err := decodeEdgeLight(value)
		if err != nil {
			return false, err
		}
		otherID := edgeIdentity(other)
		if other.From != e.From || other.Line != e.Line ||
			!bytes.HasPrefix(key, prefix) || !bytes.Equal(key[len(prefix):], otherID[:]) {
			return false, invalid("name-only primary row differs from its edge")
		}
		if other.Kind != e.Kind || other.FilePath != e.FilePath {
			return true, nil
		}
		if otherID == id {
			found = true
			if !bytes.Equal(value, raw) {
				return false, invalid("name-only owner and site rows disagree")
			}
			return true, nil
		}
		otherRank := slices.Index(placeholders, other.To)
		if otherRank < 0 {
			maybeBound = maybeBound || !graph.IsUnresolvedTarget(other.To)
			return true, nil
		}
		if first && (otherRank < rank || (otherRank == rank && bytes.Compare(otherID[:], id[:]) < 0)) {
			// A missing owner row must not silently hide this site. The earlier
			// row is also the one the incoming stream would have yielded.
			otherKey := append(keyStrings([]byte{familyEdge, edgeInRepo}, other.To, owner), otherID[:]...)
			match, err := point(s, otherKey, func(otherRaw []byte) (bool, error) { return bytes.Equal(otherRaw, value), nil })
			if err != nil {
				return false, err
			}
			if !match {
				return false, invalid("name-only site winner missing from its owner index")
			}
			first = false
		}
		return true, nil
	})
	if err == nil && !found {
		err = invalid("name-only owner edge missing from primary rows")
	}
	return first, maybeBound, err
}
