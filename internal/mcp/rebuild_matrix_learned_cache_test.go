package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestSelectedRerankWiresOnlyPopulatedLiveCaches(t *testing.T) {
	const key = "a/parser.go::Resolve"
	const path = "a/parser.go"
	ctx := context.WithValue(t.Context(), rebuildReadKey{}, &rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a"}})
	tracker := &frecencyTracker{now: func() int64 { return 1000 }}
	s := &Server{frecency: tracker, symbolRerankEmbedder: func(bool) embedding.Provider { return nil }}
	before := s.buildSymbolRerankContext(ctx, "resolve parser", rerank.QueryClassConcept)
	tracker.Record(key)
	s.cochangeMu.Lock()
	s.cochangeByFile = map[string]map[string]float64{path: {"a/token.go": 0.75}}
	s.cochangeMu.Unlock()
	require.Nil(t, before.FrecencyBoostOf, "a later access must not add a signal to the earlier context")
	require.Nil(t, before.CoChangeOf, "a later mine must not add a signal to the earlier context")
	after := s.buildSymbolRerankContext(ctx, "resolve parser", rerank.QueryClassConcept)
	require.NotNil(t, after.FrecencyBoostOf)
	require.Greater(t, after.FrecencyBoostOf(key), 1.0)
	require.Equal(t, 1.0, after.FrecencyBoostOf("parser.go::Resolve"))
	require.NotNil(t, after.CoChangeOf)
	require.Equal(t, map[string]float64{"a/token.go": 0.75}, after.CoChangeOf(path))
	require.Empty(t, after.CoChangeOf("parser.go"))
}

func TestSelectedRerankUsesStrongerOverlappingLearnedBoost(t *testing.T) {
	const query = "resolve parser"
	const id = "a/parser.go::Resolve"
	ctx := context.WithValue(t.Context(), rebuildReadKey{}, &rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a"}})
	cm := &comboManager{now: func() int64 { return 1000 }}
	for range 12 {
		cm.Record(query, id)
	}
	exact, keyword := cm.BoostMap(query)[id], cm.KeywordBoostMap(query)[id]
	require.Greater(t, keyword, 1.0, "both caches must contain this ID")
	require.Greater(t, exact, keyword)
	s := &Server{combo: cm, symbolRerankEmbedder: func(bool) embedding.Provider { return nil }}
	r := s.buildSymbolRerankContext(ctx, query, rerank.QueryClassConcept)
	require.NotNil(t, r.ComboBoostOf)
	require.Equal(t, exact, r.ComboBoostOf(id), "the stronger exact boost must replace the keyword boost")
}
