package store_pebble

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func (s *store) SymbolExactHitsViewGenerations(context.Context, string, []string, []int64, int) (map[int64][]graph.SymbolHit, []int64, error) {
	return nil, nil, notBuiltFeature("text search", "SymbolExactHitsViewGenerations")
}
func (s *store) SymbolFTSGenerationRows(context.Context, int64, string, int64, int) ([]storage.SymbolFTSRow, int64, error) {
	return nil, 0, notBuiltFeature("text search", "SymbolFTSGenerationRows")
}
func (s *store) SymbolFTSGenerationStats(context.Context, int64) (storage.SymbolFTSStats, error) {
	return storage.SymbolFTSStats{}, notBuiltFeature("text search", "SymbolFTSGenerationStats")
}
func (s *store) SymbolFTSPrefixHits(context.Context, int64, []string) (map[string]int64, error) {
	return nil, notBuiltFeature("text search", "SymbolFTSPrefixHits")
}
func (s *store) SymbolFTSScoringSnapshot(context.Context, []string) (storage.SymbolFTSStats, map[string]int64, error) {
	return storage.SymbolFTSStats{}, nil, notBuiltFeature("text search", "SymbolFTSScoringSnapshot")
}
func (s *store) SymbolFTSStats(context.Context) (storage.SymbolFTSStats, error) {
	return storage.SymbolFTSStats{}, notBuiltFeature("text search", "SymbolFTSStats")
}
func (s *store) SymbolFTSViewGenerationRows(context.Context, []int64, string, int) (map[int64][]storage.SymbolFTSRow, map[int64]bool, error) {
	return nil, nil, notBuiltFeature("text search", "SymbolFTSViewGenerationRows")
}
func (s *store) TakeFreshSymbolFTSRows(int64) ([]storage.SymbolFTSRow, bool) {
	s.must(notBuiltFeature("text search", "TakeFreshSymbolFTSRows"))
	return nil, false
}
func (s *store) TokenizeSymbolFTS(context.Context, []string) ([][]string, error) {
	return nil, notBuiltFeature("text search", "TokenizeSymbolFTS")
}
