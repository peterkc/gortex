//go:build darwin || linux

package store_pebble

import (
	"fmt"
	"testing"
)

func TestNativeCatalogOneTransitionCostIndependentOfRetainedHistory(t *testing.T) {
	var first catalogPebbleCounts
	for _, n := range []int{16, 2048} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			c := newCatalog(t)
			seedCountedHistory(t, c, n)
			for pass := range 2 {
				before := c.native.counts
				insertCountedHistory(t, c, n+pass)
				after := c.native.counts
				got := catalogPebbleCounts{Reads: after.Reads - before.Reads, Scans: after.Scans - before.Scans, Encodes: after.Encodes - before.Encodes, Writes: after.Writes - before.Writes, Syncs: after.Syncs - before.Syncs}
				// Five logical changes plus one native receipt/header/before-vector.
				want := catalogPebbleCounts{Reads: 12, Scans: 0, Encodes: 13, Writes: 8, Syncs: 1}
				if got != want {
					t.Fatal("one transition visited retained history or changed its native work", n, pass, got, want)
				}
				if n == 16 && pass == 0 {
					first = got
				} else if got != first {
					t.Fatal("native change cost depends on history size or reopen", n, pass, got, first)
				}
				t.Logf("retained=%d reopened=%t counts=%+v", n, pass != 0, got)
				root := c.root
				checkContract(t, c.Close())
				if pass == 0 {
					var err error
					c, err = openCatalog(root, catalogOptions{})
					checkContract(t, err)
					defer func() { checkContract(t, c.Close()) }()
				}
			}
		})
	}
}
