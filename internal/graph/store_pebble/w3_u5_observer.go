// Packet-v2, disposable test instrumentation for the U5 visit/refusal cohort.
package store_pebble

import (
	"encoding/json"
	"os"
)

func w3TraceFnValue() bool {
	return os.Getenv("W3_PRODUCT_CHILD") == "1" &&
		os.Getenv("W3_CORPUS") == "gortex" && os.Getenv("W3_SCOPE") == "supported"
}

func w3WriteFnValue(enc *json.Encoder, from, kind, to, file string, line int, refused bool) error {
	if enc == nil {
		return nil
	}
	return enc.Encode([]any{[]any{from, kind, to, file, line}, refused})
}
