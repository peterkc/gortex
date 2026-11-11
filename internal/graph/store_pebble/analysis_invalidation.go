package store_pebble

import (
	"bytes"

	"github.com/cockroachdb/pebble/v2"
)

// Every current graph writer uses point N/E keys; namespace range deletions
// touch only sidecars. Compare final rows once per changed identity so a batch
// that rewrites or cancels its own edits does not invalidate graph analysis.
func graphRowsChanged(before baseRows, w *baseWrite) (bool, error) {
	reader := w.b.Reader()
	seen := map[string]bool{}
	for {
		kind, key, _, ok, err := reader.Next()
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		if kind == pebble.InternalKeyKindRangeDelete {
			continue
		}
		if len(key) != 9 || (key[0] != 'N' && key[0] != 'E') || seen[string(key)] {
			continue
		}
		seen[string(key)] = true
		previous, err := before.get(key)
		if err != nil {
			return false, err
		}
		after, err := w.get(key)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(previous, after) {
			return true, nil
		}
	}
}
