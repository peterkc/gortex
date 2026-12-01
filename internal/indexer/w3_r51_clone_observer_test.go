package indexer

import (
	"context"
	"fmt"
	"math"

	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Caller holds r.mu and passes the existing quiet cut's store, never a DB path.
func (r *w3NativeRecorder) w3R51CloneCut(ctx context.Context, name string, g graph.Store) error {
	switch name {
	case "native-raw-live", "pre-framework-1", "publication":
	default:
		return nil
	}
	const repo = "" // W3 uses a standalone indexer without a repo prefix.
	stream := "r51-cl-native-" + name
	var n, blobBytes uint64
	switch s := g.(type) {
	case *store_sqlite.Store:
		gen, initialized, err := s.W3R51VisitCloneCorpus(ctx, repo, func(row store_sqlite.W3R51CloneSQLiteRow) error {
			n++
			blobBytes += uint64(len(row.Shingles))
			r.write(stream, [2]any{"sidecar", row})
			return r.err
		})
		if err != nil {
			return err
		}
		r.write(stream, [2]any{"complete", map[string]any{
			"cut": name, "repo": repo, "route": "sqlite", "view_gen": gen,
			"initialized": initialized, "rows": n, "shingle_blob_bytes": blobBytes,
		}})
	case *graph.Graph:
		if name == "publication" {
			return fmt.Errorf("R51 clone publication is not SQLite")
		}
		const pageSize = 1024
		after := ""
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			page, err := s.CloneCorpusPage(repo, after, pageSize)
			if err != nil {
				return err
			}
			for _, row := range page {
				if row.RepoPrefix != repo || row.NodeID <= after {
					return fmt.Errorf("R51 clone shadow row %q outside ordered repo scope", row.NodeID)
				}
				after = row.NodeID
				n++
				r.write(stream, [2]any{"sidecar", row})
				if r.err != nil {
					return r.err
				}
			}
			if len(page) < pageSize {
				break
			}
		}
		r.write(stream, [2]any{"complete", map[string]any{
			"cut": name, "repo": repo, "route": "shadow", "rows": n,
		}})
	default:
		return fmt.Errorf("R51 clone cut %q: unsupported store %T", name, g)
	}
	return r.err
}

func (r *w3NativeRecorder) w3R51ClonePairs(g graph.Store, repo string, threshold float64, baseline *cloneCorpusBaseline, stats CloneDetectionStats, pairs []clones.Pair) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return
	}
	const stream = "r51-cl-native-checked"
	if repo != "" || r.writers[stream] != nil || len(pairs) != stats.Pairs {
		r.err = fmt.Errorf("R51 clone pair capture: repeated detector, nonempty repo or pair count mismatch")
		return
	}
	effective := threshold
	if effective <= 0 {
		effective = clones.DefaultThreshold
	}
	r.write(stream, map[string]any{
		"record": "begin", "cut": "clone-detection", "repo": repo, "store": fmt.Sprintf("%T", g),
		"requested_threshold_bits": math.Float64bits(threshold), "effective_threshold_bits": math.Float64bits(effective),
	})
	for i, p := range pairs {
		r.write(stream, map[string]any{
			"record": "direct-pair", "ordinal": i + 1, "a": p.A, "b": p.B,
			"similarity_bits": math.Float64bits(p.Similarity),
		})
	}
	// This completion is for the detector slice, not for downstream writes.
	r.write(stream, map[string]any{
		"record": "complete", "sidecar_baseline_complete": baseline.complete,
		"corpus": baseline.corpus, "items": stats.Items, "pair_rows": len(pairs),
		"skipped_buckets": stats.SkippedBuckets, "skipped_bucket_items": stats.SkippedBucketItems,
	})
}
