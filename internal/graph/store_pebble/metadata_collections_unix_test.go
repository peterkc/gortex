//go:build darwin || linux

package store_pebble

import (
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestMetadataProducerCollectionsRoundTrip(t *testing.T) {
	values := []any{[]int{200, -404}, []int64{math.MinInt64, math.MaxInt64}, []uint64{0, math.MaxUint64}, []bool{true, false}, map[string]int{"z": -2, "a": 3}, []int{}, []int64{}, []uint64{}, []bool{}, map[string]int{}, []float64{0.25, 2}}
	for _, value := range values {
		meta := map[string]any{"contract_meta": map[string]any{"value": value}, "sibling": int64(9)}
		raw, err := encodeMetadata(meta)
		if err != nil {
			t.Fatalf("%T: %v", value, err)
		}
		got, err := decodeMetadata(raw)
		if err != nil || !reflect.DeepEqual(got, meta) {
			t.Fatalf("%T: got %#v, want %#v: %v", value, got, meta, err)
		}
	}
	// Canonical map encoding does not depend on insertion order.
	a, err := encodeMetadata(map[string]any{"counts": map[string]int{"a": 1, "z": 2}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := encodeMetadata(map[string]any{"counts": map[string]int{"z": 2, "a": 1}})
	if err != nil || !reflect.DeepEqual(a, b) {
		t.Fatal("integer maps are not canonical", err)
	}
}

func TestContractMetadataStatusCodesSurviveSeal(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "contract-meta", "v1"), "A")
	n := node("R:contract", "GET /a", "http.go", "R", "contract", graph.KindContract)
	n.Meta = map[string]any{"contract_meta": map[string]any{"status_codes": []int{200, 404}, "counts": map[string]int{"ok": 2}}, "line": 7}
	before, err := encodeMetadata(n.Meta)
	if err != nil {
		t.Fatal(err)
	}
	b.Store.AddNode(n)
	publishBuild(t, c, b, changesFor(b.Version))
	got := mustPin(t, c).Reader.GetNode(n.ID)
	if got == nil || !reflect.DeepEqual(got.Meta, n.Meta) {
		t.Fatalf("contract metadata lost: %#v", got)
	}
	after, err := encodeMetadata(n.Meta)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("writer changed caller metadata", err)
	}
}

func TestMetadataJSONExtensionsKeepTypedSiblings(t *testing.T) {
	meta := map[string]any{"extension": struct{ Value string }{Value: "kept"}, "nested": map[string]any{"extension": map[string]bool{"enabled": true}, "codes": []int{201}}, "typed": int64(7)}
	raw, err := encodeMetadata(meta)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeMetadata(raw)
	want := map[string]any{"extension": map[string]any{"Value": "kept"}, "nested": map[string]any{"extension": map[string]any{"enabled": true}, "codes": []int{201}}, "typed": int64(7)}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("extension = %#v: %v", got, err)
	}
	deep := any("leaf")
	for range 70 {
		deep = map[string]any{"child": deep}
	}
	if _, err := encodeMetadata(map[string]any{"deep": deep}); err != nil {
		t.Fatal("JSON-compatible deep extension refused", err)
	}
}

func TestMetadataUnencodableExtensionRollsBack(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	for _, value := range []any{make(chan int), func() {}, cyclic} {
		s, err := openBase(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bad := node("bad", "Bad", "bad.go", "R", "go", graph.KindFunction)
		bad.Meta = map[string]any{"extension": value}
		err = s.AddBatchChecked([]*graph.Node{node("first", "First", "a.go", "R", "go", graph.KindFunction), bad}, nil)
		if !errors.Is(err, storage.ErrCatalogInvalidValue) || s.NodeCount() != 0 || s.Err() == nil {
			t.Fatal("unencodable extension did not roll back and retain failure", err)
		}
		if err := s.Close(); err == nil {
			t.Fatal("close lost failure")
		}
	}
}

func TestMetadataCollectionCorruptionRefuses(t *testing.T) {
	for _, tag := range []byte{metaTagIntSlice, metaTagI64Slice, metaTagU64Slice, metaTagBools, metaTagIntMap} {
		raw := []byte{metaFlatMagic0, metaFlatVersion, 1, 1, 'a', tag, 1}
		if _, err := decodeMetadata(raw); err == nil {
			t.Fatalf("truncated tag %x accepted", tag)
		}
	}
	for _, body := range [][]byte{{metaTagBools, 1, 2}, {metaTagIntMap, 2, 1, 'a', 0, 1, 'a', 0}, {metaTagJSON, 1, '!'}, {metaTagIntSlice, 1, 0x80}} {
		raw := append([]byte{metaFlatMagic0, metaFlatVersion, 1, 1, 'a'}, body...)
		if _, err := decodeMetadata(raw); err == nil {
			t.Fatalf("corrupt collection accepted: %x", body)
		}
	}
	// The integer decoder must also reject a truncated signed varint in a map.
	raw := []byte{metaFlatMagic0, metaFlatVersion, 1, 1, 'a', metaTagIntMap, 1, 1, 'b'}
	raw = binary.AppendUvarint(raw, 128)
	raw = raw[:len(raw)-1]
	if _, err := decodeMetadata(raw); err == nil {
		t.Fatal("truncated map integer accepted")
	}
}
