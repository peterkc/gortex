package store_pebble

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

const (
	checkoutExactQuery = "Target"
	checkoutRankQuery  = "needle needle" // Multi-term, so this must use postings.
	checkoutNamedID    = "repo/src/a.py::Target"
	checkoutEmptyID    = "src/b.py::Target"
	checkoutGlobalID   = "external::bucket::Target"
	checkoutRepoStubID = "repo/external-call::bucket::Target"
)

func TestRebuildSearchStrictCheckout(t *testing.T) {
	t.Run("reopened Search", func(t *testing.T) {
		head := reopenCheckoutSearchHead(t, false)
		s := stageRead(t, head)
		ctx := t.Context()
		count, err := s.SymbolFTSCount()
		require.NoError(t, err)
		require.Equal(t, 4, count)

		legacyExact, err := s.SearchSymbolsRepoScopedContext(ctx, checkoutExactQuery, []string{"repo"}, 1)
		require.NoError(t, err)
		require.Equal(t, []graph.SymbolHit{{NodeID: checkoutGlobalID, Score: 100}}, legacyExact)
		legacyRank, err := s.SearchSymbolsRepoScopedContext(ctx, checkoutRankQuery, []string{"repo"}, 1)
		require.NoError(t, err)
		require.Len(t, legacyRank, 1)
		require.Equal(t, checkoutGlobalID, legacyRank[0].NodeID)
		allRank, err := s.SearchSymbols(checkoutRankQuery, 4)
		require.NoError(t, err)
		require.Len(t, allRank, 4)
		for i, id := range []string{checkoutGlobalID, checkoutRepoStubID, checkoutNamedID, checkoutEmptyID} {
			require.Equal(t, id, allRank[i].NodeID)
			require.Positive(t, allRank[i].Score)
			if i != 0 {
				require.Greater(t, allRank[i-1].Score, allRank[i].Score)
			}
		}
		legacyAll, err := s.SearchSymbols(checkoutRankQuery, 1)
		require.NoError(t, err)
		require.Equal(t, legacyRank, legacyAll)
		memoRows := len(s.searchMemo)

		for _, tc := range []struct {
			name, owner string
			wantRank    graph.SymbolHit
		}{
			{"named", "repo", allRank[2]},
			{"standalone", "", allRank[3]},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hits, err := s.SearchSymbolsCheckoutContext(t.Context(), checkoutExactQuery, tc.owner, 1)
				require.NoError(t, err)
				require.Equal(t, []graph.SymbolHit{{NodeID: tc.wantRank.NodeID, Score: 100}}, hits)
				hits, err = s.SearchSymbolsCheckoutContext(t.Context(), checkoutRankQuery, tc.owner, 1)
				require.NoError(t, err)
				require.Equal(t, []graph.SymbolHit{tc.wantRank}, hits)
			})
		}
		for _, query := range []string{checkoutExactQuery, checkoutRankQuery} {
			hits, err := s.SearchSymbolsCheckoutContext(ctx, query, "absent", 1)
			require.NoError(t, err)
			require.Empty(t, hits, "a different checkout has hits; do not retry there")
		}
		require.Len(t, s.searchMemo, memoRows)
		hits, err := s.SearchSymbolsRepoScopedContext(ctx, checkoutRankQuery, []string{"repo"}, 1)
		require.NoError(t, err)
		require.Equal(t, legacyRank, hits)
		hits, err = s.SearchSymbols(checkoutRankQuery, 1)
		require.NoError(t, err)
		require.Equal(t, legacyAll, hits)

		t.Run("only selected partition is read", func(t *testing.T) {
			posts := rebuildSearchRows(t, s, searchKey("post", "", "needle"))
			require.Len(t, posts, 2)
			for _, r := range posts {
				require.NoError(t, head.db.Set(r.key, []byte{0xff}, pebble.NoSync))
			}
			key := searchKey("exact", "", checkoutExactQuery, checkoutGlobalID)
			require.NoError(t, head.db.Set(key, nil, pebble.NoSync))
			broken := stageRead(t, head)
			for _, query := range []string{checkoutExactQuery, checkoutRankQuery} {
				hits, err := broken.SearchSymbolsCheckoutContext(t.Context(), query, "repo", 1)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				require.Equal(t, checkoutNamedID, hits[0].NodeID)
				hits, err = broken.SearchSymbolsCheckoutContext(t.Context(), query, "", 1)
				require.Error(t, err, "fault must be visible when this partition is selected")
				require.Nil(t, hits)
			}
		})

		t.Run("selected node failure", func(t *testing.T) {
			key := keyStrings([]byte{familyNode}, checkoutNamedID)
			for _, damage := range []struct {
				name  string
				apply func() error
			}{
				{"missing", func() error { return head.db.Delete(key, pebble.NoSync) }},
				{"corrupt", func() error { return head.db.Set(key, []byte{0xff}, pebble.NoSync) }},
			} {
				t.Run(damage.name, func(t *testing.T) {
					require.NoError(t, damage.apply())
					broken := stageRead(t, head)
					for _, query := range []string{checkoutExactQuery, checkoutRankQuery} {
						hits, err := broken.SearchSymbolsCheckoutContext(t.Context(), query, "repo", 1)
						require.ErrorIs(t, err, errInvalidRecord, query)
						require.Nil(t, hits, query)
					}
				})
			}
		})
	})

	t.Run("saved zero versus missing stats", func(t *testing.T) {
		head := reopenCheckoutSearchHead(t, true)
		s := stageRead(t, head)
		for _, query := range []string{checkoutExactQuery, checkoutRankQuery} {
			hits, err := s.SearchSymbolsCheckoutContext(t.Context(), query, "repo", 1)
			require.NoError(t, err)
			require.Empty(t, hits)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		hits, err := s.SearchSymbolsCheckoutContext(ctx, checkoutRankQuery, "repo", 1)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, hits)

		require.NoError(t, head.db.Delete(searchKey("stats"), pebble.NoSync))
		broken := stageRead(t, head)
		for _, query := range []string{checkoutExactQuery, checkoutRankQuery} {
			hits, err := broken.SearchSymbolsCheckoutContext(t.Context(), query, "repo", 1)
			require.ErrorIs(t, err, errInvalidRecord)
			require.ErrorContains(t, err, "missing checkout search statistics")
			require.Nil(t, hits)
			hits, err = broken.SearchSymbols(query, 1)
			require.NoError(t, err, "legacy zero-stat behavior is unchanged")
			require.Empty(t, hits)
		}
	})
}

func reopenCheckoutSearchHead(t *testing.T, empty bool) *Head {
	t.Helper()
	ctx := t.Context()
	const profile = FullProfile
	const namedPath, standalonePath = "repo/src/a.py", "src/b.py"
	worker := newBuild(t, profile)
	headDir := filepath.Join(t.TempDir(), "head")
	head, err := OpenHead(headDir, testHeadIncarnation, profile)
	require.NoError(t, err)
	t.Cleanup(func() {
		if head != nil {
			require.NoError(t, head.Close())
		}
	})
	manifest, err := PrepareManifest(ctx, t.TempDir(), []ManifestFile{
		{Path: namedPath, Kind: 'f', Language: "python"},
		{Path: standalonePath, Kind: 'f', Language: "python"},
	}, Witness{Input: HeadDigest{1}, Recipe: HeadDigest{2}, Stage: StageManifest, Profile: profile}, testHeadIncarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	for _, n := range []*graph.Node{
		{ID: checkoutNamedID, RepoPrefix: "repo", FilePath: namedPath, Name: checkoutExactQuery, Kind: graph.KindFunction, Language: "python"},
		{ID: checkoutEmptyID, FilePath: standalonePath, Name: checkoutExactQuery, Kind: graph.KindFunction, Language: "python"},
	} {
		require.NoError(t, worker.AddParsedFile(n.RepoPrefix, ParseFacts{
			Nodes: []*graph.Node{n}, File: graph.FileMetaRow{FilePath: n.FilePath, NodeCount: 1},
		}))
	}
	fileGraph, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, manifest.Incarnation)
	require.NoError(t, err)
	base, err := worker.RetainFileGraph(ctx, fileGraph)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, fileGraph)
	require.NoError(t, err)
	worker.AddBatch([]*graph.Node{
		{ID: checkoutGlobalID, FilePath: "external::bucket", Name: checkoutExactQuery, Kind: graph.KindFunction},
		{ID: checkoutRepoStubID, RepoPrefix: "repo", FilePath: "repo/external-call::bucket", Name: checkoutExactQuery, Kind: graph.KindFunction},
	}, nil)
	derived := publishRebuildSearchDerived(t, worker, head, base)
	docs := map[string]string{
		checkoutGlobalID:   "needle needle needle needle needle needle needle needle",
		checkoutRepoStubID: "needle needle needle needle needle",
		checkoutNamedID:    "needle needle needle",
		checkoutEmptyID:    "needle filler filler",
	}
	stage, err := worker.PrepareSearch(ctx, t.TempDir(), derived.Witness, derived.Incarnation, func(n *graph.Node) (string, bool) {
		text, ok := docs[n.ID]
		return text, ok && !empty
	})
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, stage)
	require.NoError(t, err)
	require.NoError(t, head.Close())
	head = nil
	head, err = OpenHead(headDir, testHeadIncarnation, profile)
	require.NoError(t, err)
	require.NoError(t, stageRead(t, head).RequireStage(StageSearch))
	return head
}
