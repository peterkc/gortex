// Package pebbletest exposes read-only raw rows for storage tests.
package pebbletest

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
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
