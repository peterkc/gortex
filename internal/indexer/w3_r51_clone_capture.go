// R51 observer for disposable W3 exports only.
package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"

	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

type w3R51ProductCloneKey struct{}

type w3R51ProductCloneCapture struct {
	enc                 *json.Encoder
	inputs, pairs       uint64
	raw, kept, preSigned int
}

func w3R51ProductCloneApply(ctx context.Context, threshold float64, stats *rebuildCloneRelationStats, run func(context.Context) error) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || os.Getenv("W3_R51_CL") != "1" {
		return run(ctx)
	}
	return store_pebble.W3ProductRows("r51-cl-product-checked.ndjson.gz", true, func(enc *json.Encoder) error {
		effective := threshold
		if effective <= 0 {
			effective = clones.DefaultThreshold
		}
		if err := enc.Encode(map[string]any{
			"record": "begin", "cut": "applyRebuildCloneRelations", "repo": "",
			"requested_threshold_bits": math.Float64bits(threshold), "effective_threshold_bits": math.Float64bits(effective),
		}); err != nil {
			return err
		}
		capture := w3R51ProductCloneCapture{enc: enc}
		if err := run(context.WithValue(ctx, w3R51ProductCloneKey{}, &capture)); err != nil {
			return err
		}
		if capture.raw != stats.Signatures.Corpus || capture.kept != stats.Signatures.Kept ||
			capture.preSigned != stats.Signatures.Signed || capture.pairs != stats.Direct.Pairs {
			return fmt.Errorf("R51 clone observer totals differ from completed producer: raw=%d kept=%d signed=%d pairs=%d, stats=%+v",
				capture.raw, capture.kept, capture.preSigned, capture.pairs, *stats)
		}
		return enc.Encode(map[string]any{
			"record": "complete", "stats": stats, "input_rows": capture.inputs, "pair_rows": capture.pairs,
		})
	})
}

// Called from the actual second pass after the working-node stamp sink accepts
// the checked row. Shingles are passed only to the encoder; never sorted here.
func (c *w3R51ProductCloneCapture) signature(row rebuildCloneInput, sig clones.Signature, kept bool) error {
	var signature *string
	var inputSignature *string
	if kept {
		encoded := clones.EncodeSignature(sig)
		signature = &encoded
	}
	if row.Signed != nil {
		encoded := clones.EncodeSignature(*row.Signed)
		inputSignature = &encoded
		c.preSigned++
	} else {
		c.raw++
		if kept {
			c.kept++
		}
	}
	c.inputs++
	return c.enc.Encode(map[string]any{
		"record": "checked-input", "ordinal": c.inputs, "id": row.ID, "file": row.FilePath,
		"effective_language": row.Language, "line": row.Line, "tokens": row.Tokens,
		"shingles": row.Shingles, "input_signature": inputSignature, "signature": signature,
	})
}

func (c *w3R51ProductCloneCapture) pair(pair clones.Pair) error {
	c.pairs++
	return c.enc.Encode(map[string]any{
		"record": "direct-pair", "ordinal": c.pairs, "a": pair.A, "b": pair.B,
		"similarity_bits": math.Float64bits(pair.Similarity),
	})
}
