//go:build darwin || linux

package store_pebble

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestMetadataJSONIntegersKeepPrecision(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("exact int fixture needs 64-bit int")
	}
	for _, count := range []int64{7, 9007199254740993} {
		t.Run(strconv.FormatInt(count, 10), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "base")
			s, err := openBase(path)
			if err != nil {
				t.Fatal(err)
			}
			n := node("R:json", "JSON", "a.go", "R", "go", graph.KindFunction)
			n.Meta = map[string]any{"extension": struct {
				Count int64 `json:"count"`
			}{count}, "typed": int64(9)}
			if err := s.AddBatchChecked([]*graph.Node{n}, nil); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = openBase(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			})
			want := map[string]any{"extension": map[string]any{"count": int(count)}, "typed": int64(9)}
			if got := s.GetNode(n.ID); got == nil || !reflect.DeepEqual(got.Meta, want) {
				t.Fatalf("JSON integer after reopen = %#v, want %#v", got, want)
			}
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "json-integer", "v1"), "A")
			b.Store.AddNode(n)
			publishBuild(t, c, b, changesFor(b.Version))
			if got := mustPin(t, c).Reader.GetNode(n.ID); got == nil || !reflect.DeepEqual(got.Meta, want) {
				t.Fatalf("JSON integer after publication = %#v, want %#v", got, want)
			}
		})
	}
}

func TestMetadataJSONNumericConventions(t *testing.T) {
	for _, key := range []string{"confidence", "coverage_pct", "score", "similarity", "churn_rate", "rate", "timestamp", "ts", "count", "fraction"} {
		text := "7"
		var want any = int(7)
		switch key {
		case "confidence", "coverage_pct", "score", "similarity", "churn_rate", "rate":
			want = float64(7)
		case "timestamp", "ts":
			want = int64(7)
		case "fraction":
			text, want = "1.25", float64(1.25)
		}
		for _, value := range []any{json.Number(text), map[string]json.Number{key: json.Number(text)}, []json.Number{json.Number(text)}} {
			raw, err := encodeMetadata(map[string]any{key: value})
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodeMetadata(raw)
			if err != nil {
				t.Fatal(err)
			}
			expected := want
			switch value.(type) {
			case map[string]json.Number:
				expected = map[string]any{key: want}
			case []json.Number:
				expected = []any{want}
			}
			if !reflect.DeepEqual(got[key], expected) {
				t.Fatalf("%s %T = %#v, want %#v", key, value, got[key], expected)
			}
		}
	}
	for _, text := range []string{"{", "7 8", "7 garbage"} {
		raw := append([]byte{metaFlatMagic0, metaFlatVersion, 1, 1, 'a', metaTagJSON}, binary.AppendUvarint(nil, uint64(len(text)))...)
		raw = append(raw, text...)
		if _, err := decodeMetadata(raw); err == nil {
			t.Fatalf("malformed JSON accepted: %q", text)
		}
	}
	// JSON arrays keep all elements; numeric normalization must not inherit the
	// legacy status_codes []string conversion that drops integer elements.
	raw, err := encodeMetadata(map[string]any{"extension": struct {
		Codes []int `json:"status_codes"`
	}{[]int{200, 404}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeMetadata(raw)
	want := map[string]any{"extension": map[string]any{"status_codes": []any{int(200), int(404)}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("integer elements lost: %#v, %v", got, err)
	}
	_, err = encodeMetadata(map[string]any{"bad": make(chan int)})
	if !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal("unencodable JSON refusal changed", err)
	}
}
