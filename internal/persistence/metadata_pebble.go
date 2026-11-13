package persistence

import "github.com/cockroachdb/pebble/v2"

// CommitMetadata is the synchronous commit boundary for the catalog and authored
// metadata databases. Their opens must leave the WAL enabled. Pebble's default
// fatal logger terminates the process on a commit-pipeline failure.
func CommitMetadata(batch *pebble.Batch) error {
	return batch.Commit(pebble.Sync)
}
