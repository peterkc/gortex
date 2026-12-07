package indexer

import (
	"iter"
	"maps"
	"slices"
)

func orderedEarlyContractIDs(ids rebuildEarlyContractIDs) iter.Seq2[string, error] {
	if ids == nil {
		return nil
	}
	return func(yield func(string, error) bool) {
		for _, id := range slices.Sorted(maps.Keys(ids)) {
			if !yield(id, nil) {
				return
			}
		}
	}
}
