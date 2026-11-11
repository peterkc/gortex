package store_pebble

import (
	"encoding/binary"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

func TestBaseCodecAndReferenceRefusals(t *testing.T) {
	s := newBase(t)
	n := node("a", "A", "a.go", "R", "go", graph.KindFunction)
	e := edge("a", "external::target")
	s.AddBatch([]*graph.Node{n}, []*graph.Edge{e})
	r := baseRows{s.db}
	nodeRaw, err := r.get(numberKey('N', 1))
	if err != nil {
		t.Fatal(err)
	}
	edgeRaw, err := r.get(numberKey('E', 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		raw   []byte
		word  int
		value uint64
		node  bool
	}{
		{"node flag", nodeRaw, 4, 2, true},
		{"node dictionary", nodeRaw, 5, 999, true},
		{"edge flag", edgeRaw, 4, 2, false},
		{"edge name-only flag", edgeRaw, 5, 2, false},
		{"edge provisional flag", edgeRaw, 6, 2, false},
		{"edge finite", edgeRaw, 3, math.Float64bits(math.NaN()), false},
		{"edge dictionary", edgeRaw, 7, 999, false},
		{"edge node endpoint", edgeRaw, 0, 999, false},
		{"edge terminal endpoint", edgeRaw, 1, terminalBit | 999, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := slices.Clone(tc.raw)
			binary.LittleEndian.PutUint64(raw[8*tc.word:], tc.value)
			var err error
			if tc.node {
				_, err = decodeNode(raw, r.text)
			} else {
				_, err = decodeEdge(raw, r.text, r.endpoint)
			}
			if err == nil {
				t.Fatal("corrupt record accepted")
			}
		})
	}
	for _, nodeRecord := range []bool{false, true} {
		raw := edgeRaw
		words, fields, err := decodeFields(raw, 16, 1)
		if nodeRecord {
			words, fields, err = decodeFields(nodeRaw, 15, 3)
		}
		if err != nil {
			t.Fatal(err)
		}
		metadata := 0
		if nodeRecord {
			metadata = 1
		}
		fields[metadata] = "invalid metadata"
		raw = encodeFields(words, fields...)
		if nodeRecord {
			_, err = decodeNode(raw, r.text)
		} else {
			_, err = decodeEdge(raw, r.text, r.endpoint)
		}
		if err == nil {
			t.Fatal("corrupt metadata accepted")
		}
	}
	words, fields, err := decodeFields(nodeRaw, 15, 3)
	if err != nil {
		t.Fatal(err)
	}
	fields[2] = "invalid time"
	if _, err = decodeNode(encodeFields(words, fields...), r.text); err == nil {
		t.Fatal("corrupt time accepted")
	}
	if _, err = r.edge(999); err == nil {
		t.Fatal("missing referenced edge accepted")
	}
	if _, err = keyWord([]byte{'A'}, 0); err == nil {
		t.Fatal("short index key accepted")
	}
	if err = s.db.Set(numberKey('K', 999, 999), localBytes(999), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err = r.visitNodes(numberKey('K', 999), func(*graph.Node) bool { return true }); err == nil {
		t.Fatal("missing indexed node accepted")
	}
	// Counter and ID-space failures must abort their private write transaction.
	for _, counter := range []bool{false, true} {
		isolated, err := openBase(filepath.Join(t.TempDir(), "base"))
		if err != nil {
			t.Fatal(err)
		}
		if counter {
			err = isolated.write(func(w *baseWrite) error { return w.bump([]byte{'g', 'n'}, -1) })
		} else {
			if err = isolated.db.Set([]byte{'M', 'n'}, localBytes(terminalBit-1), pebble.Sync); err != nil {
				t.Fatal(err)
			}
			err = isolated.AddBatchChecked([]*graph.Node{n}, nil)
		}
		if err == nil || isolated.Err() == nil || isolated.NodeCount() != 0 {
			t.Fatal("counter or ID-space refusal was lost")
		}
		if err = isolated.Close(); err == nil {
			t.Fatal("Close lost refusal")
		}
	}
}

func TestBaseMetadataRefusals(t *testing.T) {
	raw, err := encodeMetadata(map[string]any{"flag": true})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{raw[:1], append(slices.Clone(raw), 0), {metaFlatMagic0, 2, 0}, {metaFlatMagic0, metaFlatVersion, 1, 1, 'a', 255}, {metaFlatMagic0, metaFlatVersion, 1, 1, 'a', metaTagBool, 2}, {metaFlatMagic0, metaFlatVersion, 2, 1, 'a', metaTagNil, 1, 'a', metaTagNil}, {metaFlatMagic0, metaFlatVersion, 1, 1, 'a', metaTagString, 255}} {
		if _, err := decodeMetadata(bad); err == nil {
			t.Fatalf("corrupt metadata accepted: %x", bad)
		}
	}
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	if _, err = encodeMetadata(cyclic); err == nil {
		t.Fatal("cyclic metadata accepted")
	}
	if _, err = encodeMetadata(map[string]any{"value": math.NaN()}); err == nil {
		t.Fatal("non-finite metadata accepted")
	}
	// Extension leaves retain JSON-compatible data, without widening typed
	// siblings in the same metadata map.
	extension := map[string]any{"typed": int64(9), "extension": struct{ Value string }{Value: "kept"}}
	encoded, err := encodeMetadata(extension)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeMetadata(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if decoded["typed"] != int64(9) || decoded["extension"].(map[string]any)["Value"] != "kept" {
		t.Fatal("extension fallback lost typed sibling or value")
	}
}
