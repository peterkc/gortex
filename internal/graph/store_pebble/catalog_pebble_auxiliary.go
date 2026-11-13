package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/storage"
)

// Auxiliary records do not select a catalog version. Proof bodies may also be
// included in a selecting batch, without becoming a second logical read model.
func catalogPebbleAuxiliaryKey(key string) bool {
	if key == "a/reservation" {
		return true
	}
	parts := strings.Split(key, "/")
	if len(parts) != 3 || parts[0] != "a" || !validDigest(parts[2]) {
		return false
	}
	switch parts[1] {
	case "attempt", "failure", "stopped", "sealed", "proof":
		return true
	}
	return false
}
func catalogPebbleValidateAuxiliary(changes []catalogPebbleChange) error {
	seen := make(map[string]bool, len(changes))
	for _, change := range changes {
		if !catalogPebbleAuxiliaryKey(change.Key) || seen[change.Key] {
			return storage.ErrCatalogInvalidValue
		}
		seen[change.Key] = true
		if !change.Delete {
			if len(change.Value) > maxCatalogBytes {
				return fail(resourceCap, "native catalog metadata", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
			}
			if !json.Valid(change.Value) {
				return storage.ErrCatalogInvalidValue
			}
		}
	}
	return nil
}
func (c *catalogPebbleAdapter) auxiliary(key string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !catalogPebbleAuxiliaryKey(key) {
		return nil, storage.ErrCatalogInvalidValue
	}
	if c.db == nil || c.uncertain.Load() {
		return nil, fail(indeterminate, "read native catalog metadata; reopen catalog", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	c.counts.Reads++
	raw, closer, err := c.db.Get([]byte(key))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	value := bytes.Clone(raw)
	if err = closer.Close(); err != nil {
		return nil, err
	}
	return value, nil
}
func (c *catalogPebbleAdapter) auxiliaryAttempts() (map[string][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil || c.uncertain.Load() {
		return nil, fail(indeterminate, "read native attempts; reopen catalog", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	iter, err := c.db.NewIter(&pebble.IterOptions{LowerBound: []byte("a/attempt/"), UpperBound: []byte("a/attempt0")})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	c.counts.Scans++
	rows := map[string][]byte{}
	for iter.First(); iter.Valid(); iter.Next() {
		key := string(iter.Key())
		if !catalogPebbleAuxiliaryKey(key) {
			return nil, storage.ErrCatalogInvalidValue
		}
		rows[strings.TrimPrefix(key, "a/attempt/")] = bytes.Clone(iter.Value())
		c.counts.Reads++
	}
	if err = iter.Error(); err != nil {
		return nil, err
	}
	return rows, nil
}
func (c *catalogPebbleAdapter) commitAuxiliary(ctx context.Context, changes []catalogPebbleChange) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := contextError(ctx, "write native catalog metadata", versionRef{}); err != nil {
		return err
	}
	if err := catalogPebbleValidateAuxiliary(changes); err != nil {
		return err
	}
	if c.db == nil || c.uncertain.Load() {
		return fail(indeterminate, "write native catalog metadata; reopen catalog", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	if len(changes) == 0 {
		return nil
	}
	batch := c.db.NewBatch()
	defer batch.Close()
	for _, change := range changes {
		var err error
		if change.Delete {
			err = batch.Delete([]byte(change.Key), nil)
		} else {
			err = batch.Set([]byte(change.Key), change.Value, nil)
		}
		if err != nil {
			return err
		}
		c.counts.Writes++
	}
	c.counts.Syncs++
	if err := persistence.CommitMetadata(batch); err != nil {
		c.uncertain.Store(true)
		return fail(indeterminate, "native metadata commit; reopen catalog", versionRef{}, err)
	}
	return nil
}
