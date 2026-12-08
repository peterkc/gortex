package store_pebble

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestVisitOwnedPlaceholderSitesUsesOwnerAndPrimarySiteKeys(t *testing.T) {
	const owner = "repo"
	const bare, method = "unresolved::Pick", "unresolved::*.Pick"
	source := &graph.Node{ID: "src/main.ts::caller", RepoPrefix: owner, Kind: graph.KindFunction}
	nested := &graph.Node{ID: "src/nested/main.ts::caller", RepoPrefix: "repo/nested", Kind: graph.KindFunction}
	first := &graph.Edge{From: source.ID, To: bare, FilePath: "src/main.ts", Line: 12, Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred}
	otherShape := *first
	otherShape.To = method
	secondLine := *first
	secondLine.Line++
	secondFile := *first
	secondFile.FilePath = "src/another.ts"
	reference := *first
	reference.Kind = graph.EdgeReferences
	foreign := *first
	foreign.From = nested.ID
	foreign.Line += 10
	nonCall := otherShape
	nonCall.Kind = graph.EdgeImports
	nonCall.Line++
	b := newBuild(t, FullProfile)
	b.AddBatch([]*graph.Node{source, nested}, []*graph.Edge{first, &otherShape, &secondLine, &secondFile, &reference, &foreign, &nonCall})
	require.NoError(t, b.Publish(t.Context()))

	// The writer replaces origins on one pending identity. Insert a second
	// physical row to exercise the published key's origin tie-breaker.
	originVariant := *first
	originVariant.Origin = graph.OriginASTResolved
	originVariant.Meta = map[string]any{"origin_variant": true}
	id := edgeIdentity(&originVariant)
	key := outEdgeKey(&originVariant, id)
	raw, err := encodeEdge(&originVariant)
	require.NoError(t, err)
	require.NoError(t, b.db.Set(key, raw, pebble.Sync))
	for _, idx := range edgeIndexRows(&originVariant, id, sourceOwner{repo: owner, present: true}, key, raw) {
		require.NoError(t, b.db.Set(idx.key, idx.value, pebble.Sync))
	}
	s := snapshot(t, b)
	native, handled, err := s.GetInEdgesByNodeIDsFromRepos([]string{bare}, []string{owner})
	require.NoError(t, err)
	require.True(t, handled)
	var nativeWinner *graph.Edge
	for _, e := range native[bare] {
		if e.Kind == first.Kind && e.Line == first.Line && e.FilePath == first.FilePath {
			nativeWinner = e
			break
		}
	}
	require.NotNil(t, nativeWinner)
	methodRows, handled, err := s.GetInEdgesByNodeIDsFromRepos([]string{method}, []string{owner})
	require.NoError(t, err)
	require.True(t, handled)
	require.Contains(t, methodRows[method], &nonCall, "the non-call row must exist before testing exclusion")

	reads := trackSnapshotReads(s)
	var got []*graph.Edge
	require.NoError(t, s.VisitOwnedPlaceholderSites(t.Context(), owner, []string{bare, method}, func(e *graph.Edge, n *graph.Node, maybeBound bool) error {
		require.Equal(t, source, n)
		require.False(t, maybeBound)
		got = append(got, e)
		return nil
	}))
	require.ElementsMatch(t, []*graph.Edge{nativeWinner, &secondLine, &secondFile, &reference}, got)
	var want []string
	want = append(want, string(keyStrings([]byte{familyEdge, edgeInRepo}, bare, owner)))
	for _, e := range native[bare] {
		want = append(want, string(appendKeyLine(keyStrings([]byte{familyEdge, edgeOut}, e.From), e.Line)))
	}
	want = append(want, string(keyStrings([]byte{familyEdge, edgeInRepo}, method, owner)),
		string(appendKeyLine(keyStrings([]byte{familyEdge, edgeOut}, otherShape.From), otherShape.Line)))
	require.Equal(t, want, reads.scans, "only exact-owner and source+line seeks, no repository-wide scan")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	visits := 0
	err = s.VisitOwnedPlaceholderSites(ctx, owner, []string{bare, method}, func(*graph.Edge, *graph.Node, bool) error {
		visits++
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, visits)

	err = s.VisitOwnedPlaceholderSites(t.Context(), owner, []string{source.ID}, func(*graph.Edge, *graph.Node, bool) error {
		t.Fatal("a non-placeholder target reached the visitor")
		return nil
	})
	require.ErrorIs(t, err, errInvalidRecord)
}

func TestVisitOwnedPlaceholderSitesRejectsUncheckedRows(t *testing.T) {
	const owner, target = "repo", "unresolved::Pick"
	source := &graph.Node{ID: "src/main.ts::caller", RepoPrefix: owner, Kind: graph.KindFunction}
	edge := &graph.Edge{From: source.ID, To: target, FilePath: "src/main.ts", Line: 12, Kind: graph.EdgeCalls}
	id := edgeIdentity(edge)
	ownerKey := append(keyStrings([]byte{familyEdge, edgeInRepo}, target, owner), id[:]...)
	for _, tc := range []struct {
		name  string
		want  error
		alter func(*testing.T, *BuildStore)
	}{
		{"source owner mismatch", errInvalidRecord, func(t *testing.T, b *BuildStore) {
			nested := *source
			nested.RepoPrefix = "repo/nested"
			raw, err := encodeNode(&nested)
			require.NoError(t, err)
			require.NoError(t, b.db.Set(keyStrings([]byte{familyNode}, source.ID), raw, pebble.Sync))
		}},
		{"owner index identity mismatch", errInvalidRecord, func(t *testing.T, b *BuildStore) {
			bad := *edge
			bad.Line++
			raw, err := encodeEdge(&bad)
			require.NoError(t, err)
			require.NoError(t, b.db.Set(ownerKey, raw, pebble.Sync))
		}},
		{"missing primary edge", errInvalidRecord, func(t *testing.T, b *BuildStore) {
			require.NoError(t, b.db.Delete(outEdgeKey(edge, id), pebble.Sync))
		}},
		{"primary index identity mismatch", errInvalidRecord, func(t *testing.T, b *BuildStore) {
			// Keep the real primary row so the missing-primary guard cannot
			// hide a failure to validate another row under the same prefix.
			badID := id
			badID[0] ^= 1
			raw, err := encodeEdge(edge)
			require.NoError(t, err)
			require.NoError(t, b.db.Set(outEdgeKey(edge, badID), raw, pebble.Sync))
		}},
		{"owner and primary payload mismatch", errInvalidRecord, func(t *testing.T, b *BuildStore) {
			bad := *edge
			bad.Meta = map[string]any{"site": "different payload"}
			raw, err := encodeEdge(&bad)
			require.NoError(t, err)
			require.NoError(t, b.db.Set(outEdgeKey(edge, id), raw, pebble.Sync))
		}},
		{"absent owner group", ErrGroupOff, func(t *testing.T, b *BuildStore) {
			require.NoError(t, b.db.Set(countKey("off incoming owner", target, owner), encodeCount(1), pebble.Sync))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, DefaultProfile)
			b.AddBatch([]*graph.Node{source}, []*graph.Edge{edge})
			require.NoError(t, b.Publish(t.Context()))
			tc.alter(t, b)
			s := snapshot(t, b)
			err := s.VisitOwnedPlaceholderSites(t.Context(), owner, []string{target}, func(*graph.Edge, *graph.Node, bool) error {
				t.Fatal("unchecked name-only row reached callback")
				return nil
			})
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestVisitOwnedPlaceholderSitesRejectsMissingEarlierWinner(t *testing.T) {
	const owner, bare, method = "repo", "unresolved::Pick", "unresolved::*.Pick"
	source := &graph.Node{ID: "caller", RepoPrefix: owner, Kind: graph.KindFunction}
	first := &graph.Edge{From: source.ID, To: bare, FilePath: "src/main.ts", Line: 12, Kind: graph.EdgeCalls}
	later := *first
	later.To = method
	b := newBuild(t, FullProfile)
	b.AddBatch([]*graph.Node{source}, []*graph.Edge{first, &later})
	require.NoError(t, b.Publish(t.Context()))

	// Leave both primary rows intact, but make the earlier placeholder
	// unfindable from the incoming owner index.
	id := edgeIdentity(first)
	key := append(keyStrings([]byte{familyEdge, edgeInRepo}, bare, owner), id[:]...)
	require.NoError(t, b.db.Delete(key, pebble.Sync))
	err := snapshot(t, b).VisitOwnedPlaceholderSites(t.Context(), owner, []string{bare, method}, func(*graph.Edge, *graph.Node, bool) error {
		t.Fatal("unchecked later site reached the visitor")
		return nil
	})
	require.ErrorIs(t, err, errInvalidRecord, "a missing winner is not a successful empty scan")
}
