package store_pebble

import (
	"math"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestCanonicalEmptyMetadataMatchesNil(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "nil-first", true: "empty-first"}[reverse], func(t *testing.T) {
			s := newBase(t)
			a := &graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls}
			b := &graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls, Meta: map[string]any{}}
			if reverse {
				a, b = b, a
			}
			if err := s.addCanonicalEdges([]edgeContribution{{a, "one"}, {b, "two"}}); err != nil {
				t.Fatal(err)
			}
			if s.EdgeCount() != 1 || s.Err() != nil {
				t.Fatal("equal canonical contributions conflict")
			}
			r := baseRows{s.db}
			eid, err := r.lookupEdge(a)
			if err != nil {
				t.Fatal(err)
			}
			owners, err := r.owners(eid)
			if err != nil || len(owners) != 2 {
				t.Fatalf("owners=%v err=%v", owners, err)
			}
			if s.GetOutEdges("a")[0].Meta != nil {
				t.Fatal("empty metadata not normalized")
			}
		})
	}
}

func TestMetadataIEEEValuesRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "base")
	s, err := openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	values := []float64{math.NaN(), math.Inf(1), math.Inf(-1)}
	if err = s.AddBatchChecked([]*graph.Node{{ID: "a", Meta: map[string]any{"scalar": values[0], "values": values}}}, []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeCalls, Meta: map[string]any{"scalar": values[1]}}}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	meta := s.GetNode("a").Meta
	if !math.IsNaN(meta["scalar"].(float64)) {
		t.Fatal("NaN lost")
	}
	got := meta["values"].([]float64)
	if len(got) != 3 || !math.IsNaN(got[0]) || !math.IsInf(got[1], 1) || !math.IsInf(got[2], -1) || !math.IsInf(s.GetOutEdges("a")[0].Meta["scalar"].(float64), 1) {
		t.Fatal("IEEE values changed")
	}
}

func TestMetadataRejectsLossyExtensionTypes(t *testing.T) {
	for _, value := range []any{int32(7), []int{1, 2}, struct{ Value int }{7}, map[string]int{"line": 7}} {
		s, err := openBase(filepath.Join(t.TempDir(), "base"))
		if err != nil {
			t.Fatal(err)
		}
		err = s.AddBatchChecked([]*graph.Node{{ID: "would-land"}, {ID: "bad", Meta: map[string]any{"line": value}}}, nil)
		if err == nil {
			t.Errorf("lossy extension %T accepted", value)
		}
		if s.NodeCount() != 0 {
			t.Error("rejected metadata partially changed rows")
		}
		if s.Close() == nil {
			t.Error("write failure not retained")
		}
	}
	path := filepath.Join(t.TempDir(), "base")
	s, err := openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{"line": int(7), "typed": int64(9), "nested": map[string]any{"strings": []string{"one"}, "unsigned": uint64(5)}, "values": []any{true, float64(2)}}
	s.AddNode(&graph.Node{ID: "typed", Meta: meta})
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openBase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.GetNode("typed").Meta; !reflect.DeepEqual(got, meta) {
		t.Fatalf("typed metadata=%#v", got)
	}
}
