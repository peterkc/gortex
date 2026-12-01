// FR-47 observer for a disposable W3 test export, not the product.
package indexer

import (
	"errors"
	"os"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func w3FR47Identity(commit, binding string, spill int) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || store_pebble.W3ProductCollectorsOff() {
		return nil
	}
	return w3ProductAppend("fr47-worker.ndjson", map[string]any{
		"source_commit": commit, "binding_sha256": binding, "pid": os.Getpid(), "spill_threshold": spill,
	})
}

func w3FR47PendingStage(tag string, build *store_pebble.BuildStore) func(error) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || store_pebble.W3ProductCollectorsOff() {
		return func(err error) error { return err }
	}
	before := build.W3FR47PendingFlushBytes()
	done := w3ProductStage(tag)
	return func(err error) error {
		err = done(err)
		after := build.W3FR47PendingFlushBytes()
		return errors.Join(err, w3ProductAppend("fr47-pending-flush.ndjson", map[string]any{
			"stage": tag, "pid": os.Getpid(), "spill_threshold": w3ProductSpill(), "before_bytes": before, "after_bytes": after,
		}))
	}
}
