// R51 observer for disposable W3 exports only.
package indexer

import (
	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/graph"
)

// Only the pinned W3 arm installs this synchronous reader. It never edits
// the producer's graph, corpus, pair slice, or visit order.
var w3R51NativeClonePairs func(graph.Store, string, float64, *cloneCorpusBaseline, CloneDetectionStats, []clones.Pair)
