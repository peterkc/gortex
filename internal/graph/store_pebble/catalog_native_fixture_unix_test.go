//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/zzet/gortex/internal/persistence"
)

func nativeFixtureAuxiliary(t *testing.T, root string, changes ...catalogPebbleChange) {
	t.Helper()
	owner, err := openCatalogPebbleAdapter(filepath.Join(root, "catalog"), pebbleSpikeOptions(vfs.Default), nil)
	checkContract(t, err)
	err = owner.commitAuxiliary(t.Context(), changes)
	closeErr := owner.close()
	checkContract(t, err)
	checkContract(t, closeErr)
}

// Deliberately bypass domain codecs only to plant malformed native fixtures.
// The owner must be closed before this helper opens its database.
func nativeFixtureRaw(t *testing.T, root string, changes ...catalogPebbleChange) {
	t.Helper()
	db, err := pebble.Open(filepath.Join(root, "catalog"), &pebble.Options{ErrorIfNotExists: true})
	checkContract(t, err)
	batch := db.NewBatch()
	for _, change := range changes {
		if change.Delete {
			err = batch.Delete([]byte(change.Key), nil)
		} else {
			err = batch.Set([]byte(change.Key), change.Value, nil)
		}
		checkContract(t, err)
	}
	err = persistence.CommitMetadata(batch)
	batchErr := batch.Close()
	closeErr := db.Close()
	checkContract(t, err)
	checkContract(t, batchErr)
	checkContract(t, closeErr)
}

func nativeFixtureState(t *testing.T, root string) map[string][]byte {
	t.Helper()
	return pebbleSpikeRawRows(t, filepath.Join(root, "catalog"))
}

func nativeFixtureLiveRaw(t *testing.T, c *catalog, changes ...catalogPebbleChange) {
	t.Helper()
	batch := c.native.db.NewBatch()
	for _, change := range changes {
		var err error
		if change.Delete {
			err = batch.Delete([]byte(change.Key), nil)
		} else {
			err = batch.Set([]byte(change.Key), change.Value, nil)
		}
		checkContract(t, err)
	}
	checkContract(t, persistence.CommitMetadata(batch))
	checkContract(t, batch.Close())
}

func nativeFixtureHeaderBytes(t *testing.T, c *catalog) []byte {
	t.Helper()
	raw, closer, err := c.native.db.Get([]byte("h"))
	checkContract(t, err)
	copied := bytes.Clone(raw)
	checkContract(t, closer.Close())
	return copied
}
