// W3 disposable AC-64/81 observer. Never copy to the product branch.
package store_pebble

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

type w3HoldoutRawRow struct {
	Family string `json:"family"`
	Key json.RawMessage `json:"key"`
	StoreKey []byte `json:"store_key"`
	Bytes []byte `json:"bytes"`
	Value json.RawMessage `json:"value"`
	Receipt string `json:"receipt"`
	Restore bool `json:"restore"`
}

// Capture the installed winner and its receipt custody while both are live.
// Do not consult the later restore 'r' rows to choose the expected set.
func (b *BuildStore) W3HoldoutRaw(ctx context.Context) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || W3ProductCollectorsOff() {
		return nil
	}
	return W3ProductRows("holdout-raw-winners.ndjson.gz", true, func(enc *json.Encoder) error {
		emit := func(family string, key, value any, primary, raw []byte, receipt string, restore bool) error {
			wireKey, err := json.Marshal(key)
			if err != nil { return err }
			wireValue, err := json.Marshal(value)
			if err != nil { return err }
			return enc.Encode(w3HoldoutRawRow{family, wireKey, primary, raw, wireValue, receipt, restore})
		}
		if err := b.visitRebuildHeldNodes(ctx, func(n *graph.Node, receipt string, raw []byte) error {
			key := pendingNodeKey(n.ID)
			live, err := pendingGet(b.pending, key, copyValue)
			if err != nil { return err }
			if !bytes.Equal(live, raw) { return fmt.Errorf("holdout raw node differs from winner: %q", n.ID) }
			if receipt == "" && n.Kind != graph.KindFile { return fmt.Errorf("held checked skip is not a file: %s", n.ID) }
			// Checked deferred skip file nodes restore without parse receipts.
			return emit("N", n.ID, n, key, live, receipt, true)
		}); err != nil { return err }
		prefix := rebuildHoldoutKey('e', nil)
		return pendingVisit(ctx, b.pending, prefix, func(r row) error {
			key := r.key[len(prefix):]
			raw, err := pendingGet(b.pending, key, copyValue)
			if err != nil { return err }
			e, err := decodeEdge(raw)
			if err != nil { return err }
			if len(r.value) == 0 || !bytes.Equal(pendingEdgeKey(e), key) {
				return fmt.Errorf("holdout edge winner lacks raw custody: %v", w3EdgeKey(e))
			}
			restore := false
			if e.Kind == graph.EdgeDefines || e.Kind == graph.EdgeContains {
				owner := func(id string) (string, error) {
					return pendingGet(b.pending, rebuildHoldoutKey('n', pendingNodeKey(id)),
						func(raw []byte) (string, error) {
							d := recordCursor{buf: raw}
							path := d.str()
							return path, d.err
						})
				}
				from, err := owner(e.From)
				if err != nil { return err }
				to, err := owner(e.To)
				if err != nil { return err }
				restore = from == string(r.value) && to == from
			}
			return emit("E", w3EdgeKey(e), w3ProductEdgeValue(e), key, raw, string(r.value), restore)
		})
	})
}

// Run after the real restoration, before Relations. The pre-restore snapshot
// lives only across that one call. Compare primary bytes, not re-encoded JSON.
func (b *BuildStore) w3HoldoutCheckRestore(ctx context.Context, before *pebble.Snapshot) (err error) {
	f, err := os.Open(filepath.Join(os.Getenv("W3_OUT"), "holdout-raw-winners.ndjson.gz"))
	if err != nil { return err }
	defer func() { err = errors.Join(err, f.Close()) }()
	z, err := gzip.NewReader(f)
	if err != nil { return err }
	defer func() { err = errors.Join(err, z.Close()) }()
	dec := json.NewDecoder(z)
	var adds uint64
	return W3ProductRows("holdout-restored.ndjson.gz", true, func(enc *json.Encoder) error {
		for {
			var r w3HoldoutRawRow
			if err := dec.Decode(&r); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil { return err }
			pre, err := pendingGet(before, r.StoreKey, copyValue)
			if err != nil { return err }
			live, err := pendingGet(b.pending, r.StoreKey, copyValue)
			if err != nil { return err }
			// The product checked each manifest capture before deleting the
			// private holdout prefix. Read that exact proof from the pre-snapshot.
			proofTag := byte('s')
			if r.Family == "E" { proofTag = 'w' }
			proof, err := pendingGet(before, rebuildHoldoutKey(proofTag, r.StoreKey), copyValue)
			if err != nil { return err }
			var afterValue any
			if live != nil {
				if r.Family == "N" {
					afterValue, err = decodeNode(live)
				} else {
					var e *graph.Edge
					e, err = decodeEdge(live)
					if err == nil { afterValue = w3ProductEdgeValue(e) }
				}
				if err != nil { return err }
			}
			manifest := proof != nil && bytes.Equal(pre, proof) && bytes.Equal(live, proof)
			if err := enc.Encode([]any{r.Family, r.Key, map[string]any{
				"raw": r, "before_bytes": pre, "after_bytes": live, "after_value": afterValue,
				"manifest_proof": proof, "manifest_retained": manifest,
			}}); err != nil { return err }
			if manifest {
				continue
			}
			if proof != nil { return fmt.Errorf("holdout manifest proof differs: %s %s", r.Family, r.Key) }
			if r.Restore {
				if pre != nil || !bytes.Equal(live, r.Bytes) {
					return fmt.Errorf("holdout restore missing, changed or overwrote %s %s", r.Family, r.Key)
				}
				if r.Family == "E" {
					custody, err := readRebuildEdgeCustody(b.pending, r.StoreKey)
					if err != nil { return err }
					if custody.raw != nil || custody.proof != 0 || custody.source != "" {
						return fmt.Errorf("holdout restore gained non-raw custody: %s", r.Key)
					}
				}
				adds++
			} else if r.Family == "E" && bytes.Equal(live, r.Bytes) {
				return fmt.Errorf("holdout edge equals raw winner without proved restore custody: %s", r.Key)
			}
		}
		// All old N/E must be byte-identical. The complete primary count
		// increase must equal the already checked individually restored keys.
		var delta uint64
		for _, prefix := range [][]byte{{familyNode}, {familyEdge, edgeOut}} {
			if err := pendingVisit(ctx, before, prefix, func(r row) error {
				same, err := pendingGet(b.pending, r.key, func(v []byte) (bool, error) {
					return bytes.Equal(r.value, v), nil
				})
				if err != nil { return err }
				if !same { return fmt.Errorf("holdout restore changed a supported row: %x", r.key) }
				return nil
			}); err != nil { return err }
			if err := pendingVisit(ctx, b.pending, prefix, func(r row) error {
				found, err := pendingGet(before, r.key, fnPointerPresent)
				if !found { delta++ }
				return err
			}); err != nil { return err }
		}
		if delta != adds { return fmt.Errorf("holdout added %d primary rows, expected %d", delta, adds) }
		return enc.Encode([]any{"restore-summary", "primary-N/E", map[string]uint64{"additions": adds}})
	})
}

func w3HoldoutPositionOne(ids map[string]string) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || W3ProductCollectorsOff() {
		return nil
	}
	return W3ProductRows("holdout-position-1-ids.ndjson", false, func(enc *json.Encoder) error {
		return enc.Encode(ids)
	})
}
func W3HoldoutPositionOneDispatch(ids map[string]string, selected bool) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || W3ProductCollectorsOff() { return nil }
	return W3ProductRows("holdout-position-1-dispatch.ndjson", false, func(enc *json.Encoder) error {
		return enc.Encode(map[string]any{"ids":ids,"selected":selected})
	})
}
