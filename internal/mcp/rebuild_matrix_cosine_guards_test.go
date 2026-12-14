package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search/rerank"
)

type matrixCosineBackend struct {
	rebuildVectorBackend
	embedderRequests int
}

func (b *matrixCosineBackend) Embedder() embedding.Provider {
	b.embedderRequests++
	return b.rebuildVectorBackend.Embedder()
}

func TestSelectedCosineRefinementHonorsConfigurationAndCandidateCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		pair    bool
	}{{"enabled pair", true, true}, {"disabled pair", false, true}, {"singleton", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			s, root, read := newRebuildParityServer(t, true)
			s.searchCfg.CosineRerank = &tc.enabled
			s.engine.SetRerank(rerank.New([]rerank.Signal{rerank.BM25Signal{}}, map[string]float64{rerank.SignalBM25: 1}))
			store := s.graph.(*store_sqlite.Store)
			first := paritySearchFunction("a.go::First", "First", "a.go")
			rows := []*graph.Node{first}
			text := map[string]string{first.ID: "RankingProbe"}
			a := nativeParityNode(s, read, first).ID
			require.NoError(t, store.UpsertEmbedding(a, []float32{0, 1}))
			want := []string{a}
			if tc.pair {
				second := paritySearchFunction("z.go::Second", "Second", "z.go")
				rows = append(rows, second)
				text[second.ID] = "RankingProbe"
				z := nativeParityNode(s, read, second).ID
				require.NoError(t, store.UpsertEmbedding(z, []float32{1, 0}))
				if tc.enabled {
					want = []string{z, a}
				} else {
					want = []string{a, z}
				}
			}
			backend := &matrixCosineBackend{rebuildVectorBackend: rebuildVectorBackend{orderedBackend: newOrderedBackend(), embedder: projectedTextEmbedder{}}}
			s.engine.SetSearch(backend)
			head := publishRebuildRankingSearch(t, rows, nil, text)
			read.snapshot = head.OpenSnapshotWithPublicationID()
			t.Cleanup(func() { require.NoError(t, read.snapshot.Close()) })
			read.engine = s.engine.WithSnapshotSearch(t.Context(), read.snapshot)
			ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
			ctx = context.WithValue(ctx, rebuildReadKey{}, read)
			ctx = context.WithValue(ctx, admittedSearchScopeKey{}, admittedSearchScope{root: root, resolved: ResolvedScope{Applied: "repo:a", RepoAllow: map[string]bool{"a": true}}})
			reply := matrixSearchReply(t, s, ctx, map[string]any{"query": "RankingProbe", "query_class": "concept"})
			require.Equal(t, want, rebuildRankingIDs(reply))
			if tc.enabled && tc.pair {
				require.Equal(t, 1, backend.embedderRequests)
			} else {
				require.Zero(t, backend.embedderRequests, "disabled or singleton search must not open the Native refinement path")
			}
		})
	}
}
