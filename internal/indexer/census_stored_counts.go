package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// SetCensusCatalog installs the catalog paired with the native graph. Call during setup.
func (idx *Indexer) SetCensusCatalog(catalog viewGenerationCatalog) {
	idx.censusCatalog = catalog
}

// SetCensusCatalog supplies the same catalog to each per-repository Indexer. Call during setup.
func (mi *MultiIndexer) SetCensusCatalog(catalog viewGenerationCatalog) {
	mi.censusCatalog = catalog
}

// The startup census's counts, reused.
//
// A clean census (cleanCensusResult) runs only after ChangedSinceMtimes has
// proved the tree unchanged since the last index, and it reported the
// repository's node and edge counts by counting them: an exact COUNT(*) per
// repository (repoNodeEdgeCount → RepoMemoryEstimate). On the clone that was
// 52.6 s of reads on one start and about 600 s on another (one read 170.5 s),
// paid again on every start of the same store. The counts the last index
// stored in repo_index_state describe the same rows, so the clean path takes
// them from there and counts only when nothing is stored.
//
// The state is read at the generation the indexer writes (an output
// generation, or generation zero), and, when that generation holds no state —
// an output generation that is a clean copy of its parent — at its parent.
//
// The other count sites keep counting: the full index, the HEAD-move
// reconcile, the file deletion path and the full-root pass all change rows.

// cleanCensusCounts counts the clean censuses that counted rows (tests and
// measurement).
var cleanCensusCounts atomic.Int64

// cleanCensusRepoCounts is the node and edge count a clean census reports:
// the stored counts when the state holds them, otherwise one count, stored
// when no state row exists at all.
func (idx *Indexer) cleanCensusRepoCounts(ctx context.Context) (nodes, edges int, err error) {
	stored, generation, found, usable, err := idx.storedCensusCounts(ctx)
	if err != nil {
		return 0, 0, err
	}
	if usable {
		idx.lastRepoCounts.Store(&repoCountSnapshot{nodes: stored.NodeCount, edges: stored.EdgeCount})
		idx.logCensusCounts("stored", generation, stored.NodeCount, stored.EdgeCount)
		return stored.NodeCount, stored.EdgeCount, nil
	}
	cleanCensusCounts.Add(1)
	nodes, edges = idx.repoNodeEdgeCount()
	if !found {
		// Nothing stored: store the count, so the next start reuses it. A
		// row that exists without counts is left alone (its extractor
		// versions and baseline are not the census's to restamp).
		idx.persistRepoIndexState(nil, idx.rootPath, "", nodes, edges, providerOutputStamp{})
	}
	idx.logCensusCounts("counted", generation, nodes, edges)
	return nodes, edges, nil
}

// storedCensusCounts reads the repository's stored state at the indexer's
// generation, or at its parent when the generation holds none. found reports
// that a state row exists at the generation read; usable that it carries
// counts.
func (idx *Indexer) storedCensusCounts(ctx context.Context) (state graph.RepoIndexState, generation int64, found, usable bool, err error) {
	reader, ok := idx.graph.(graph.RepoIndexStateReader)
	if !ok {
		// Ephemeral stores need no durable cache: actual counting supplies the
		// answer, and persistRepoIndexState skips the unsupported durable write.
		return state, 0, false, false, nil
	}
	if st, isStore := idx.graph.(generationIdentity); isStore && st.SharesSymbolSearchCore(idx.graph) {
		generation = st.ViewGeneration()
	}
	state, found, err = reader.GetRepoIndexState(idx.repoPrefix)
	if err != nil {
		return state, generation, false, false, fmt.Errorf("indexer: read clean census index state: %w", err)
	}
	if found && (state.NodeCount > 0 || state.EdgeCount > 0) {
		return state, generation, true, true, nil
	}
	st, isStore := idx.graph.(generationStoreSource)
	if found || generation <= 0 {
		return state, generation, found, false, nil
	}
	if !isStore || idx.censusCatalog == nil {
		return state, generation, false, false, fmt.Errorf("indexer: read clean census generation requires generation source and catalog: %w", errors.ErrUnsupported)
	}
	// An output generation with no state of its own: a clean copy of its
	// parent carries the parent's rows, so the parent's counts describe it.
	row, rowFound, err := idx.censusCatalog.GetViewGeneration(ctx, generation)
	if err != nil {
		return state, generation, false, false, fmt.Errorf("indexer: read clean census generation: %w", err)
	}
	if !rowFound {
		return state, generation, false, false, nil
	}
	parent, ok := st.AtGenerationStore(row.BaseGenerationID).(graph.RepoIndexStateReader)
	if !ok {
		return state, generation, false, false, fmt.Errorf("indexer: read clean census parent index state requires reader: %w", errors.ErrUnsupported)
	}
	parentState, parentFound, err := parent.GetRepoIndexState(idx.repoPrefix)
	if err != nil {
		return state, generation, false, false, fmt.Errorf("indexer: read clean census parent index state: %w", err)
	}
	if !parentFound || (parentState.NodeCount == 0 && parentState.EdgeCount == 0) {
		return state, generation, false, false, nil
	}
	return parentState, row.BaseGenerationID, true, true, nil
}

func (idx *Indexer) logCensusCounts(source string, generation int64, nodes, edges int) {
	if idx.logger == nil {
		return
	}
	idx.logger.Info("indexer: clean census counts",
		zap.String("repo", idx.repoPrefix), zap.String("source", source),
		zap.Int64("generation", generation), zap.Int("nodes", nodes), zap.Int("edges", edges))
}
