package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestSnapshotNameCandidatesParity(t *testing.T) {
	nodes := []*graph.Node{
		{ID: "a", Kind: graph.KindFunction, Name: "Alpha", FilePath: "x.go", RepoPrefix: "r", Meta: map[string]any{"is_test": true}},
		{ID: "b", Kind: graph.KindFunction, Name: "Alpha", FilePath: "x.go", RepoPrefix: "r", Meta: map[string]any{"doc": "body"}},
		{ID: "c", Kind: graph.KindFunction, Name: "Alpha", FilePath: "x.go", RepoPrefix: "r"},
		{ID: "d", Kind: graph.KindFunction, Name: "Alpha", FilePath: "x.go", RepoPrefix: "other"},
		{ID: "e", Kind: graph.KindFunction, Name: "Älpha", FilePath: "x.go", RepoPrefix: "r"},
		{ID: "f", Kind: graph.KindFunction, Name: "[]alpha*", FilePath: "x.go", RepoPrefix: "r"},
	}
	sql, _, s := pairedSnapshot(t, nodes, nil)
	ctx := t.Context()
	scope := graph.LocalizationNodeScope{RepoAllow: map[string]bool{"r": true}, ExcludeTests: true, Kinds: map[graph.NodeKind]bool{graph.KindFunction: true}}
	for _, limit := range []int{1, 9} {
		want, err := sql.FindNodesByNameBounded(ctx, "Alpha", scope, limit)
		require.NoError(t, err)
		got, err := s.FindNodesByNameBounded(ctx, "Alpha", scope, limit)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.NotEmpty(t, got.Nodes)
		require.Equal(t, "b", got.Nodes[0].ID)
		require.Nil(t, got.Nodes[0].Meta)
		want, err = sql.FindFileNodesBounded(ctx, "x.go", scope, limit)
		require.NoError(t, err)
		got, err = s.FindFileNodesBounded(ctx, "x.go", scope, limit)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	omitted, err := s.FindFileNodesBounded(ctx, "x.go", graph.LocalizationNodeScope{ExcludeFiles: map[string]bool{"x.go": true}}, 1)
	require.NoError(t, err)
	require.Empty(t, omitted)
	filter := graph.NameSearchFilter{RepoAllow: map[string]bool{"r": true}, Accept: func(n *graph.Node) bool {
		require.Empty(t, n.Meta)
		require.Empty(t, n.QualName)
		return n.ID != "a"
	}}
	for _, needle := range []string{"ALPHA", "älpha", "[]alpha*", "missing"} {
		want, err := sql.FindNodesByNameContainingFilteredContext(ctx, needle, 1, filter)
		require.NoError(t, err)
		got, err := s.FindNodesByNameContainingFilteredContext(ctx, needle, 1, filter)
		require.NoError(t, err)
		require.Equal(t, want, got)
		want, more, err := sql.FindFoldedNameCandidatesContext(ctx, needle, 1, filter)
		require.NoError(t, err)
		got, gotMore, err := s.FindFoldedNameCandidatesContext(ctx, needle, 1, filter)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, more, gotMore)
	}
	folded, more, err := s.FindFoldedNameCandidatesContext(ctx, "älpha", 1, filter)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, folded, 1)
	require.Equal(t, "e", folded[0].ID)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.FindNodesByNameBounded(stopped, "Alpha", scope, 1)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = s.FindFoldedNameCandidatesContext(stopped, "alpha", 1, filter)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, s.ReadError())
}

func TestSnapshotNameGramIntersectionBounds(t *testing.T) {
	nodes := []*graph.Node{
		{ID: "a", Kind: graph.KindFunction, Name: "ABC-bcd", RepoPrefix: "repo"}, // both grams, not the substring
		{ID: "b", Kind: graph.KindFunction, Name: "xAbCd", RepoPrefix: "repo"},
		{ID: "c", Kind: graph.KindFunction, Name: "ABCD", RepoPrefix: "repo/sub"},
		{ID: "d", Kind: graph.KindFunction, Name: "ABAB"},
		{ID: "e", Kind: graph.KindFunction, Name: "ABABA"},
		{ID: "f", Kind: graph.KindFunction, Name: "[ÄλÄ]"},
	}
	for i := range 40 {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("0-noise-%02d", i), Kind: graph.KindFunction, Name: "abc-only", RepoPrefix: "repo"})
	}
	sql, _, s := pairedSnapshot(t, nodes, nil)
	reads := trackSnapshotReads(s)
	key := func(id string) string { return string(keyStrings([]byte{familyNode}, id)) }
	ctx := t.Context()
	for _, limit := range []int{1, 0, -1} {
		reads.points = nil
		want := sql.FindNodesByNameContaining("aBcD", limit)
		got := s.FindNodesByNameContaining("aBcD", limit)
		require.Equal(t, want, got)
		wantReads := []string{key("a"), key("b"), key("c")}
		if limit == 1 {
			wantReads = wantReads[:2]
		}
		require.Equal(t, wantReads, reads.points)
	}
	filter := graph.NameSearchFilter{RepoAllow: map[string]bool{"repo": true}}
	reads.points = nil
	want, err := sql.FindNodesByNameContainingFilteredContext(ctx, "abcd", 1, filter)
	require.NoError(t, err)
	got, err := s.FindNodesByNameContainingFilteredContext(ctx, "abcd", 1, filter)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, []string{key("a"), key("b"), key("b")}, reads.points)
	reads.points = nil
	want, more, err := sql.FindFoldedNameCandidatesContext(ctx, "abcd", 1, graph.NameSearchFilter{})
	require.NoError(t, err)
	got, gotMore, err := s.FindFoldedNameCandidatesContext(ctx, "abcd", 1, graph.NameSearchFilter{})
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, more, gotMore)
	require.Equal(t, []string{key("a"), key("b"), key("c"), key("c")}, reads.points)
	for _, needle := range []string{"a", "ab", "[", "missing", ""} {
		require.Equal(t, sql.FindNodesByNameContaining(needle, 0), s.FindNodesByNameContaining(needle, 0))
	}
	reads.scans = nil
	require.Equal(t, sql.FindNodesByNameContaining("ababa", 0), s.FindNodesByNameContaining("ababa", 0))
	require.ElementsMatch(t, []string{
		string(keyStrings([]byte{familyName, nameGram}, "aba")),
		string(keyStrings([]byte{familyName, nameGram}, "bab")),
	}, reads.scans)
	unicodeMatch := s.FindNodesByNameContaining("äλä", 0)
	require.Len(t, unicodeMatch, 1)
	require.Equal(t, "f", unicodeMatch[0].ID)
	reads.points = nil
	require.Empty(t, s.FindNodesByNameContaining("abc-not-found", 0))
	require.Empty(t, reads.points)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.FindNodesByNameContainingFilteredContext(stopped, "abcd", 1, filter)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = s.FindFoldedNameCandidatesContext(ctx, "abcd", 0, filter)
	require.Error(t, err)
	require.Empty(t, reads.points)
	require.NoError(t, s.ReadError())
}

func TestSnapshotNameGramPostingCap(t *testing.T) {
	const needle = "abcdefghijklmnopqrstuvwxyz0123456789"
	nodes := []*graph.Node{
		{ID: "a", Kind: graph.KindFunction, Name: needle},
		{ID: "b", Kind: graph.KindFunction, Name: "prefix-" + needle + "-suffix"},
	}
	sql, _, s := pairedSnapshot(t, nodes, nil)
	reads := trackSnapshotReads(s)
	for _, limit := range []int{1, 0} {
		reads.scans = nil
		got := s.FindNodesByNameContaining(needle, limit)
		require.Equal(t, sql.FindNodesByNameContaining(needle, limit), got)
		require.NotEmpty(t, got)
		require.LessOrEqual(t, len(reads.scans), 8)
	}
	require.NoError(t, s.ReadError())
}

func TestVisitExactNameContextRejectsMismatchedNode(t *testing.T) {
	node := &graph.Node{ID: "node", Name: "Pick", Kind: graph.KindFunction}
	b := newBuild(t, FullProfile)
	b.AddBatch([]*graph.Node{node}, nil)
	require.NoError(t, b.Publish(t.Context()))

	// Keep the exact-name index but change the name on the indexed node.
	renamed := *node
	renamed.Name = "Other"
	raw, err := encodeNode(&renamed)
	require.NoError(t, err)
	require.NoError(t, b.db.Set(keyStrings([]byte{familyNode}, node.ID), raw, pebble.Sync))
	err = snapshot(t, b).VisitExactNameContext(t.Context(), node.Name, func(*graph.Node) error {
		t.Fatal("a node with the wrong exact name reached the visitor")
		return nil
	})
	require.ErrorIs(t, err, errInvalidRecord)
}

func TestSnapshotNameCandidatesProjectHydratedMetadata(t *testing.T) {
	b := newBuild(t, FullProfile)
	b.AddBatch([]*graph.Node{
		{ID: "a", Name: "Resolve", Kind: graph.KindFunction, Meta: map[string]any{"sort": "z"}},
		{ID: "b", Name: "Resolve", Kind: graph.KindFunction, Meta: map[string]any{"sort": "a"}},
	}, nil)
	require.NoError(t, b.Publish(t.Context()))
	s := snapshot(t, b)
	filter := graph.NameSearchFilter{
		FullNode:    true,
		ProjectedID: func(n *graph.Node) string { v, _ := n.Meta["sort"].(string); return v },
	}
	containing, err := s.FindNodesByNameContainingFilteredContext(t.Context(), "resolve", 1, filter)
	require.NoError(t, err)
	require.Len(t, containing, 1)
	require.Equal(t, "b", containing[0].ID, "containing sort uses full metadata before cutoff")
	folded, _, err := s.FindFoldedNameCandidatesContext(t.Context(), "resolve", 1, filter)
	require.NoError(t, err)
	require.Len(t, folded, 1)
	require.Equal(t, "b", folded[0].ID, "folded sort uses full metadata before cutoff")
}

// failSecondCandidateRead leaves the gram lookup intact and faults hydration.
type failSecondCandidateRead struct {
	snapshotReader
	key   string
	fault error
	reads int
}

func (r *failSecondCandidateRead) Get(key []byte) ([]byte, io.Closer, error) {
	if string(key) == r.key {
		r.reads++
		if r.reads == 2 {
			return nil, nil, r.fault
		}
	}
	return r.snapshotReader.Get(key)
}

func TestSnapshotNameCandidateHydrationRefusesFaults(t *testing.T) {
	fault := errors.New("injected name candidate hydration fault")
	for _, tc := range []struct {
		name                    string
		full, projected, folded bool
		fault                   error
	}{
		{"containing_full_read", true, false, false, fault},
		{"containing_full_missing", true, false, false, pebble.ErrNotFound},
		{"folded_full_read", true, false, true, fault},
		{"ordinary_output_read", false, false, false, fault},
		{"projected_output_read", false, true, false, fault},
		{"projected_output_missing", false, true, false, pebble.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			b.AddBatch([]*graph.Node{{ID: "a", Name: "Resolve", Kind: graph.KindFunction}}, nil)
			require.NoError(t, b.Publish(t.Context()))
			s := snapshot(t, b)
			s.snap = &failSecondCandidateRead{s.snap, string(keyStrings([]byte{familyNode}, "a")), tc.fault, 0}
			filter := graph.NameSearchFilter{FullNode: tc.full}
			if tc.projected {
				filter.ProjectedID = func(n *graph.Node) string { return n.ID }
			}
			var err error
			if tc.folded {
				_, _, err = s.FindFoldedNameCandidatesContext(t.Context(), "resolve", 1, filter)
			} else {
				_, err = s.FindNodesByNameContainingFilteredContext(t.Context(), "resolve", 1, filter)
			}
			if tc.fault == pebble.ErrNotFound {
				require.ErrorContains(t, err, "missing")
			} else {
				require.ErrorIs(t, err, tc.fault)
			}
		})
	}
}
