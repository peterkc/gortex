package indexer

import (
	"context"
	"errors"
)

const rebuildReceiptLimit = 256 << 20 // D160 Part 2; CAP.md

type rebuildReceiptBudget struct {
	limit int64
	used  int64
	peak  int64
}

func newRebuildReceiptBudget() *rebuildReceiptBudget {
	return &rebuildReceiptBudget{limit: rebuildReceiptLimit}
}

// Each owner refunds only its own bytes; a cache borrower can outlive a
// different receipt's raw read. The worker performs these calls serially.
type rebuildReceiptLease struct {
	budget *rebuildReceiptBudget
	used   int64
}

func (l *rebuildReceiptLease) reserve(ctx context.Context) func(int64) error {
	if l == nil {
		return nil
	}
	return func(n int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := l.budget
		if n < 0 || n > b.limit-b.used {
			return errParseEntryTooLarge
		}
		b.used += n
		b.peak = max(b.peak, b.used)
		l.used += n
		return nil
	}
}

func (l *rebuildReceiptLease) refund(n int64) {
	l.used -= n
	l.budget.used -= n
}

func (l *rebuildReceiptLease) release() {
	if l != nil {
		l.refund(l.used)
	}
}

// The callback owns decoding and never retains aliases into raw. Charge
// its detached allocations to the caller's separate lease.
func (s rebuildParseStore) withReceiptRaw(ctx context.Context, key rebuildDigest, lease *rebuildReceiptLease, read func([]byte)) error {
	var rawLease *rebuildReceiptLease
	if lease != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		rawLease = &rebuildReceiptLease{budget: lease.budget}
		defer rawLease.release()
	}
	raw, err := s.readCharged(key, rawLease.reserve(ctx))
	if err != nil {
		return err
	}
	read(raw)
	return nil
}

func rebuildReceiptError(err error) bool {
	return errors.Is(err, errParseEntryTooLarge) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
