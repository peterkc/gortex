// Disposable D126 evidence exporter; no effect on Product writers.
package indexer

import (
	"compress/gzip"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type w3R53ProductRef struct {
	Stream string          `json:"stream"`
	Line   int             `json:"line"`
	Row    json.RawMessage `json:"row"`
}

// Keep the actual pending-row witness and its exact primary bytes. Use
// the existing observer files, not a fresh write or a regenerated receipt.
func w3R53ProductRawCustody(t *testing.T, fixture, manifest, out string, rows []w3R53MiniObservation) {
	t.Helper()
	keys := make(map[string]bool)
	physical := make(map[string]bool)
	for _, observation := range rows {
		if observation.Cut != "raw-admission" {
			continue
		}
		for _, row := range observation.Rows {
			var e struct {
				From string `json:"from"`
				Kind string `json:"kind"`
				To   string `json:"to"`
				File string `json:"file_path"`
				Line int64  `json:"line"`
			}
			require.NoError(t, json.Unmarshal(row, &e))
			key, err := json.Marshal([]any{e.From, e.Kind, e.To, e.File, e.Line})
			require.NoError(t, err)
			keys[string(key)] = true
			// Match the observer's pending key format, not an edge hash.
			pk := []byte("E\x01")
			for _, field := range []string{e.From, e.Kind, e.To, e.File} {
				pk = append(pk, strings.ReplaceAll(field, "\x00", "\x00\xff")...)
				pk = append(pk, 0, 0)
			}
			pk = binary.BigEndian.AppendUint64(pk, uint64(e.Line)^(1<<63))
			physical[hex.EncodeToString(pk)] = true
		}
	}
	refs := w3R53ProductReadRefs(t, out, "raw-admission-edge-custody.ndjson.gz", func(w []json.RawMessage) bool {
		return len(w) == 3 && string(w[0]) == `"E"` && keys[string(w[1])]
	})
	refs = append(refs, w3R53ProductReadRefs(t, out, "raw-admission-physical.ndjson.gz", func(w []json.RawMessage) bool {
		return len(w) == 2 && physical[strings.Trim(string(w[0]), `"`)]
	})...)
	b, err := json.Marshal(map[string]any{"fixture": fixture, "manifest_sha256": manifest, "refs": refs})
	require.NoError(t, err)
	require.LessOrEqual(t, len(b), 64<<10, "Product fixture custody record exceeds cap")
	fmt.Printf("R53_MINICORPUS_RAW_CUSTODY %s\n", b)
}

func w3R53ProductReadRefs(t *testing.T, out, stream string, keep func([]json.RawMessage) bool) []w3R53ProductRef {
	t.Helper()
	f, err := os.Open(filepath.Join(out, stream))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	z, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer func() { require.NoError(t, z.Close()) }()
	dec := json.NewDecoder(z)
	var refs []w3R53ProductRef
	for line := 1; ; line++ {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if err == io.EOF {
			return refs
		}
		require.NoError(t, err)
		var w []json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &w))
		if keep(w) {
			refs = append(refs, w3R53ProductRef{Stream: stream, Line: line, Row: raw})
		}
	}
}
