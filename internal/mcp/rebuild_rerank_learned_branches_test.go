package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestSelectedRerankLearnedSignalSources(t *testing.T) {
	const query = "resolve parser"
	const id = "a/parser.go::Resolve"
	ctx := context.WithValue(t.Context(), rebuildReadKey{}, &rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a"}})
	for _, kind := range []string{"exact", "keyword"} {
		t.Run(kind, func(t *testing.T) {
			cm := &comboManager{now: func() int64 { return 1000 }}
			for range 4 {
				cm.Record(query, id)
			}
			if kind == "exact" {
				cm.kwStore = persistence.KeywordStore{}
			} else {
				cm.store = persistence.ComboStore{}
			}
			s := &Server{combo: cm, symbolRerankEmbedder: func(bool) embedding.Provider { return nil }}
			r := s.buildSymbolRerankContext(ctx, query, rerank.QueryClassConcept)
			require.NotNil(t, r.ComboBoostOf, "a single learned source must be enough")
			require.Greater(t, r.ComboBoostOf(id), 1.0, "learned boost must use the projected ID")
			require.Equal(t, 1.0, r.ComboBoostOf("parser.go::Resolve"))
		})
	}
	t.Run("feedback", func(t *testing.T) {
		fm := &feedbackManager{}
		require.NoError(t, fm.Record(persistence.FeedbackEntry{Task: query, Useful: []string{id}}))
		s := &Server{feedback: fm, symbolRerankEmbedder: func(bool) embedding.Provider { return nil }}
		r := s.buildSymbolRerankContext(ctx, query, rerank.QueryClassConcept)
		require.NotNil(t, r.FeedbackOf, "selected rerank must expose feedback independently of combo")
		require.Positive(t, r.FeedbackOf(id), "feedback must use the projected ID")
	})
}

func TestSelectedRerankAllowsMissingOrEmptyHistory(t *testing.T) {
	ctx := context.WithValue(t.Context(), rebuildReadKey{}, &rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a"}})
	for _, fm := range []*feedbackManager{nil, {}} {
		s := &Server{feedback: fm, symbolRerankEmbedder: func(bool) embedding.Provider { return nil }}
		require.NotPanics(t, func() {
			r := s.buildSymbolRerankContext(ctx, "resolve parser", rerank.QueryClassConcept)
			require.Nil(t, r.FrecencyBoostOf, "missing frecency store")
			require.Nil(t, r.FeedbackOf, "missing or empty feedback store")
		})
	}
}

type erroredRerankProvider struct{ embedding.Provider }

func (erroredRerankProvider) Embed(context.Context, string) ([]float32, error) {
	return []float32{1}, context.Canceled
}

func TestRerankProviderSelectionKeepsUnavailableCosineDisabled(t *testing.T) {
	t.Run("cancelled before lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r := &rerank.Context{}
		setSymbolSemanticCosine(ctx, r, "needle", func() embedding.Provider {
			t.Error("cancelled request started provider lookup")
			return nil
		})
		require.Nil(t, r.QueryVec)
	})
	t.Run("unavailable provider", func(t *testing.T) {
		r := &rerank.Context{}
		require.NotPanics(t, func() { setSymbolSemanticCosine(t.Context(), r, "needle", func() embedding.Provider { return nil }) })
		require.Nil(t, r.EmbedText)
	})
	t.Run("failed embedding", func(t *testing.T) {
		r := &rerank.Context{}
		setSymbolSemanticCosine(t.Context(), r, "needle", func() embedding.Provider { return erroredRerankProvider{} })
		require.Nil(t, r.QueryVec, "a vector returned with an error must not participate in scoring")
	})
}
