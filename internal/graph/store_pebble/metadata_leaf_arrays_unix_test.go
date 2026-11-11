//go:build darwin || linux

package store_pebble

import (
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestMetadataJSONLeafSliceShapesPreserveAllElements(t *testing.T) {
	stringKeys := []string{"path_param_names", "query_params", "status_codes", "notes", "methods", "arg_names", "repos", "usings", "global_usings", "using_static", "scoped_usings", "global_using_static"}
	for _, key := range stringKeys {
		t.Run(key, func(t *testing.T) {
			type leaf map[string]any // JSON fallback rather than the ordinary typed-map codec
			meta := map[string]any{"extension": leaf{key: []string{"one", "two"}, "mixed": []any{"one", 2}}}
			raw, err := encodeMetadata(meta)
			checkContract(t, err)
			got, err := decodeMetadata(raw)
			checkContract(t, err)
			expected := []string{"one", "two"}
			value := got["extension"].(map[string]any)[key]
			if !reflect.DeepEqual(value, expected) {
				t.Fatalf("leaf array=%#v (%T)", value, value)
			}
		})
	}
	for _, key := range []string{"response_envelope", "ef_fluent"} {
		t.Run(key, func(t *testing.T) {
			type leaf map[string]any
			raw, err := encodeMetadata(map[string]any{"extension": leaf{key: []map[string]any{{"count": 9007199254740993}, {"name": "two"}}}})
			checkContract(t, err)
			got, err := decodeMetadata(raw)
			checkContract(t, err)
			want := []map[string]any{{"count": 9007199254740993}, {"name": "two"}}
			if !reflect.DeepEqual(got["extension"].(map[string]any)[key], want) {
				t.Fatal("map leaf lost shape or numeric precision")
			}
		})
	}
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "leaf-arrays", "V1"), "One")
	type leaf map[string]any
	n := node("R:leaf", "Leaf", "R/a.go", "R", "go", graph.KindContract)
	n.Meta = map[string]any{"extension": leaf{"status_codes": []int{200, 404}, "notes": []any{"keep", 3}, "response_envelope": []any{map[string]any{"x": 1}, "keep"}, "ef_fluent": []map[string]any{}}}
	checkContract(t, b.Store.(*store).AddBatchChecked([]*graph.Node{n}, nil))
	publishBuild(t, c, b, changesFor(b.Version))
	mapped := c.primary.AtGenerationStore(b.Store.(*store).ViewGeneration())
	got := mapped.GetNode(n.ID).Meta["extension"].(map[string]any)
	if !reflect.DeepEqual(got["status_codes"], []any{200, 404}) || !reflect.DeepEqual(got["notes"], []any{"keep", 3}) || !reflect.DeepEqual(got["response_envelope"], []any{map[string]any{"x": 1}, "keep"}) || !reflect.DeepEqual(got["ef_fluent"], []map[string]any{}) {
		t.Fatalf("mixed/empty arrays=%#v", got)
	}
}
