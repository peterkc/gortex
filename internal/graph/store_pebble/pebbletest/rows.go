// Package pebbletest provides raw Pebble fixtures for tests only.
package pebbletest

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// ReadRows copies rows from a head directory in key order. The range is
// [lower, upper); a nil bound leaves that end open.
func ReadRows(ctx context.Context, dir string, lower, upper []byte) (rows []struct{ Key, Value []byte }, err error) {
	db, err := pebble.Open(dir, &pebble.Options{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	it, err := db.NewIterWithContext(ctx, &pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return nil, fmt.Errorf("open iterator: %w", err)
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	var previous []byte
	for ok := it.First(); ok; ok = it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := bytes.Clone(it.Key())
		if previous != nil && bytes.Compare(previous, key) >= 0 {
			return nil, fmt.Errorf("iterator non-increasing key %x", key)
		}
		previous = key
		value, err := it.ValueAndErr()
		if err != nil {
			return nil, fmt.Errorf("iterator value for %x: %w", key, err)
		}
		rows = append(rows, struct{ Key, Value []byte }{key, bytes.Clone(value)})
	}
	if err := errors.Join(ctx.Err(), it.Error()); err != nil {
		return nil, fmt.Errorf("iterator terminal: %w", err)
	}
	return rows, nil
}

// VisitRows visits the rows of a closed database in strictly increasing key
// order. Bounds are [lower, upper), with nil leaving an end open. The visitor
// must not modify or retain key or value after returning.
func VisitRows(ctx context.Context, dir string, lower, upper []byte, visit func(key, value []byte) error) (err error) {
	db, err := pebble.Open(dir, &pebble.Options{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	it, err := db.NewIterWithContext(ctx, &pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return fmt.Errorf("open iterator: %w", err)
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	var previous []byte
	for ok, first := it.First(), true; ok; ok, first = it.Next(), false {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := it.Key()
		if !first && bytes.Compare(previous, key) >= 0 {
			return fmt.Errorf("iterator non-increasing key %x", key)
		}
		previous = append(previous[:0], key...)
		value, err := it.ValueAndErr()
		if err != nil {
			return fmt.Errorf("iterator value for %x: %w", key, err)
		}
		if err := visit(key, value); err != nil {
			return err
		}
	}
	if err := errors.Join(ctx.Err(), it.Error()); err != nil {
		return fmt.Errorf("iterator terminal: %w", err)
	}
	return nil
}

// WriteRows writes a small fixture into a fresh directory and closes it.
func WriteRows(dir string, rows map[string]string) (err error) {
	db, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	for key, value := range rows {
		if err := db.Set([]byte(key), []byte(value), pebble.Sync); err != nil {
			return err
		}
	}
	return nil
}

// OpenHeadWithCorruptOutgoingEdgeKey changes the key (not the value) of
// the one outgoing edge in a private, closed test checkpoint and reopens it.
func OpenHeadWithCorruptOutgoingEdgeKey(path, incarnation string, profile store_pebble.Profile) (*store_pebble.Head, error) {
	if err := corruptOutgoingEdgeKey(path); err != nil {
		return nil, err
	}
	return store_pebble.OpenHead(path, incarnation, profile)
}

func corruptOutgoingEdgeKey(path string) (err error) {
	filter := bloom.FilterPolicy(10)
	db, err := pebble.Open(path, &pebble.Options{Filters: map[string]pebble.FilterPolicy{filter.Name(): filter}})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	// The primary outgoing edge family is E,1 (see store_pebble/keys.go).
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte{'E', 1}, UpperBound: []byte{'E', 2}})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	oneEdge := errors.New("fixture must have one materialized primary edge")
	if !it.First() {
		return errors.Join(oneEdge, it.Error())
	}
	key := bytes.Clone(it.Key())
	raw, err := it.ValueAndErr()
	if err != nil {
		return err
	}
	value := bytes.Clone(raw)
	if it.Next() {
		return oneEdge
	}
	if err := it.Error(); err != nil {
		return err
	}

	// Flip the identity suffix without changing the source prefix.
	wrongKey := bytes.Clone(key)
	wrongKey[len(wrongKey)-1] ^= 1
	batch := db.NewBatch()
	defer func() { err = errors.Join(err, batch.Close()) }()
	if err := batch.Delete(key, nil); err != nil {
		return err
	}
	if err := batch.Set(wrongKey, value, nil); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}
