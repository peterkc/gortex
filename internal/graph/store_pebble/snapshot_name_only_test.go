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
	b := newBuild(t, FullProfile)
	b.AddBatch([]*graph.Node{source, nested}, []*graph.Edge{first, &otherShape, &secondLine, &secondFile, &reference, &foreign})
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
