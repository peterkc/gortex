package store_pebble

import (
	"context"
	"errors"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

var errNotBuilt = errors.New("capability not built")

type notBuiltError struct{ Capability string }

func (e *notBuiltError) Error() string { return fmt.Sprintf("%s: %s", errNotBuilt, e.Capability) }
func (e *notBuiltError) Unwrap() error { return errNotBuilt }
func notBuiltFeature(capability, operation string) error {
	return fail(unsupported, operation, versionRef{}, &notBuiltError{Capability: capability})
}

var _ graph.SymbolSearcher = (*store)(nil)
var _ graph.ContentSearcher = (*store)(nil)
var _ graph.VectorSearcher = (*store)(nil)
var _ graph.SymbolFTSCounter = (*store)(nil)
var _ graph.SymbolFTSNormalizationState = (*store)(nil)
var _ graph.SymbolFTSBatchUpserter = (*store)(nil)
var _ graph.SymbolFTSRepoResetter = (*store)(nil)
var _ graph.SymbolFTSBatchDeleter = (*store)(nil)
var _ graph.SymbolFTSRepoReplacer = (*store)(nil)
var _ graph.ContentFTSBatchReplacer = (*store)(nil)
var _ graph.SymbolBundleSearcher = (*store)(nil)
var _ graph.ScopedSymbolBundleSearcher = (*store)(nil)
var _ graph.AtomicVectorCorpusInstaller = (*store)(nil)

func (s *store) UpsertSymbolFTS(string, string) error {
	return notBuiltFeature("text search", "UpsertSymbolFTS")
}
func (s *store) BulkUpsertSymbolFTS(string, []graph.SymbolFTSItem) error {
	return notBuiltFeature("text search", "BulkUpsertSymbolFTS")
}
func (s *store) BatchUpsertSymbolFTS([]graph.SymbolFTSItem) error {
	return notBuiltFeature("text search", "BatchUpsertSymbolFTS")
}
func (s *store) BuildSymbolIndex() error { return notBuiltFeature("text search", "BuildSymbolIndex") }
func (s *store) SearchSymbols(string, int) ([]graph.SymbolHit, error) {
	return nil, notBuiltFeature("text search", "SearchSymbols")
}
func (s *store) SymbolFTSCount() (int, error) {
	return 0, notBuiltFeature("text search", "SymbolFTSCount")
}
func (s *store) GetSymbolFTSNormalization(string) (string, bool, error) {
	return "", false, notBuiltFeature("text search", "GetSymbolFTSNormalization")
}
func (s *store) SetSymbolFTSNormalization(string, string) error {
	return notBuiltFeature("text search", "SetSymbolFTSNormalization")
}
func (s *store) ResetSymbolFTS(string) error { return notBuiltFeature("text search", "ResetSymbolFTS") }
func (s *store) BatchDeleteSymbolFTS([]string) error {
	return notBuiltFeature("text search", "BatchDeleteSymbolFTS")
}
func (s *store) ReplaceSymbolFTS(string, func(func([]graph.SymbolFTSItem) error) error) error {
	return notBuiltFeature("text search", "ReplaceSymbolFTS")
}
func (s *store) WipeContent(string) error { return notBuiltFeature("text search", "WipeContent") }
func (s *store) WipeContentFile(string) error {
	return notBuiltFeature("text search", "WipeContentFile")
}
func (s *store) AppendContent(string, []graph.ContentFTSItem) error {
	return notBuiltFeature("text search", "AppendContent")
}
func (s *store) SearchContent(string, string, int) ([]graph.ContentHit, error) {
	return nil, notBuiltFeature("text search", "SearchContent")
}
func (s *store) BuildContentIndex() error { return notBuiltFeature("text search", "BuildContentIndex") }
func (s *store) ScanContent(string, func(string, string, string) bool) error {
	return notBuiltFeature("text search", "ScanContent")
}
func (s *store) ReplaceContentFiles(string, []graph.ContentFTSFileReplacement) error {
	return notBuiltFeature("text search", "ReplaceContentFiles")
}
func (s *store) SearchSymbolBundles(string, int) ([]graph.SymbolBundle, error) {
	return nil, notBuiltFeature("text search", "SearchSymbolBundles")
}
func (s *store) SearchSymbolBundlesRepoScoped(string, []string, int) ([]graph.SymbolBundle, error) {
	return nil, notBuiltFeature("text search", "SearchSymbolBundlesRepoScoped")
}
func (s *store) UpsertEmbedding(string, []float32) error {
	return notBuiltFeature("vectors", "UpsertEmbedding")
}
func (s *store) BulkUpsertEmbeddings([]graph.VectorItem) error {
	return notBuiltFeature("vectors", "BulkUpsertEmbeddings")
}
func (s *store) BuildVectorIndex(int) error { return notBuiltFeature("vectors", "BuildVectorIndex") }
func (s *store) SimilarTo([]float32, int) ([]graph.VectorHit, error) {
	return nil, notBuiltFeature("vectors", "SimilarTo")
}
func (s *store) GetEmbeddings([]string) map[string][]float32 {
	s.must(notBuiltFeature("vectors", "GetEmbeddings"))
	return nil
}
func (s *store) ReplaceVectorCorpus(context.Context, string, int, []graph.VectorCorpusItem) (graph.VectorCorpusStats, error) {
	return graph.VectorCorpusStats{}, notBuiltFeature("vectors", "ReplaceVectorCorpus")
}
func (s *store) VectorCorpusStats(context.Context, int) (graph.VectorCorpusStats, error) {
	return graph.VectorCorpusStats{}, notBuiltFeature("vectors", "VectorCorpusStats")
}
func (s *store) VectorCorpusStatsForRepo(context.Context, string, int) (graph.VectorCorpusStats, error) {
	return graph.VectorCorpusStats{}, notBuiltFeature("vectors", "VectorCorpusStatsForRepo")
}
