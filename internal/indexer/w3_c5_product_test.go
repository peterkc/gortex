// W3 C5 controls and search reads in the disposable product test package.
package indexer

import (
	"encoding/json"
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/search"
)

func TestW3C5FactsControls(t *testing.T) {
	if os.Getenv("W3_OUT") == "" {
		t.Setenv("W3_OUT", t.TempDir())
	}
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{"TestRebuildContractFactsNativeParity", TestRebuildContractFactsNativeParity},
		{"TestRebuildContractTransformedHandlerPrecomputation", TestRebuildContractTransformedHandlerPrecomputation},
		{"TestRebuildContractReceiptRefusesMissingOrMismatchedAcceptedBytes", TestRebuildContractReceiptRefusesMissingOrMismatchedAcceptedBytes},
		{"TestRebuildEarlyContractReceiptRefusals", TestRebuildEarlyContractReceiptRefusals},
		{"TestRebuildEndpointConstantCandidateLimit", TestRebuildEndpointConstantCandidateLimit},
		{"TestRebuildProviderBodyCheckedReplay", TestRebuildProviderBodyCheckedReplay},
		{"TestRebuildContractProducerNativeSeal", TestRebuildContractProducerNativeSeal},
		{"TestRebuildContractFactsNoHiddenFallback", TestRebuildContractFactsNoHiddenFallback},
	}
	passed := make([]string, 0, len(cases))
	for _, c := range cases {
		require.True(t, t.Run(c.name, func(t *testing.T) {
			defer func() { require.False(t, t.Skipped()) }()
			c.run(t)
		}))
		passed = append(passed, c.name)
	}
	require.NoError(t, store_pebble.W3ProductRows("c5-product-controls.ndjson", false, func(enc *json.Encoder) error {
		return enc.Encode(passed)
	}))
}

func w3C5ProductRank(t *testing.T, s *store_pebble.Snapshot) {
	t.Helper()
	require.NoError(t, store_pebble.W3ProductRows("c5-rank.ndjson", false, func(enc *json.Encoder) error {
		for _, query := range []string{"main", "OverlayFile", "GET", "POST", "http"} {
			hits, err := s.SearchSymbolsRepoScopedContext(t.Context(), query, nil, 50)
			if err != nil {
				return err
			}
			bits := make([][2]any, len(hits))
			for i, hit := range hits {
				bits[i] = [2]any{hit.NodeID, math.Float64bits(hit.Score)}
			}
			prefixes, ok := search.FTSRankTerms(query)
			require.True(t, ok)
			counts, err := s.W3C5PrefixCounts(prefixes)
			if err != nil {
				return err
			}
			if err := enc.Encode([3]any{"prefix-counts", query, counts}); err != nil {
				return err
			}
			if err := enc.Encode([3]any{"hits", query, bits}); err != nil {
				return err
			}
		}
		return nil
	}))
}
