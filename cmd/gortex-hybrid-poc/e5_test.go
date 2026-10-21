package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestResolverEdgeAdmission(t *testing.T) {
	cases := []struct {
		name   string
		edge   graph.Edge
		retain bool
	}{
		{"pending target", graph.Edge{To: "unresolved::X", Kind: graph.EdgeReturns}, true},
		{"pending source", graph.Edge{From: "unresolved::X", To: "F", Kind: graph.EdgeArgOf}, true},
		{"external attribution", graph.Edge{To: "src::stdlib::fmt::Println", Kind: graph.EdgeReturnsTo}, true},
		{"import evidence", graph.Edge{To: "src/a.go", Kind: graph.EdgeImports}, true},
		{"call-site evidence", graph.Edge{To: "F", Kind: graph.EdgeReferences}, true},
		{"method evidence", graph.Edge{To: "T", Kind: graph.EdgeMemberOf}, true},
		{"settled return", graph.Edge{To: "T", Kind: graph.EdgeReturns}, false},
		{"parameter ownership", graph.Edge{To: "F", Kind: graph.EdgeParamOf}, false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolverEdge(&tt.edge); got != tt.retain {
				t.Fatalf("retain=%v, want %v", got, tt.retain)
			}
		})
	}
}

func TestReducedChunkRoundTripAndCorruption(t *testing.T) {
	dir, err := os.MkdirTemp(outputBase, "test-reduced-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	n := &graph.Node{ID: "a.go::F", FilePath: "a.go"}
	retained := &graph.Edge{From: n.ID, To: "a.go::G", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3}
	streamed := &graph.Edge{From: "a.go::p", To: n.ID, Kind: graph.EdgeParamOf, FilePath: "a.go", Line: 2, Meta: map[string]any{"nested": []string{"preserved"}}}
	a := artifact{Path: "a.go", Blob: "abc", Prefix: "src", Version: "test", Nodes: []*graph.Node{n}, Edges: []*graph.Edge{retained, streamed}}
	if _, _, err := writeArtifact(filepath.Join(dir, "input.gob.gz"), a); err != nil {
		t.Fatal(err)
	}
	m := manifest{Prefix: "src", Version: "test", Files: []fileRecord{{Path: a.Path, Blob: a.Blob, Artifact: "input.gob.gz", Nodes: 1, Edges: 2}}}
	g := graph.New()
	g.AddBatch(a.Nodes, []*graph.Edge{retained})
	output := filepath.Join(dir, "output.gob.gz")
	count, err := writeReduced(output, dir, m, g)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("streamed %d, want 1", count)
	}
	got, err := readArtifact(output)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Edges, a.Edges) || !reflect.DeepEqual(got.Nodes, a.Nodes) {
		t.Fatalf("chunk payload changed: %+v", got)
	}
	if _, err := writeReduced(output, dir, m, g); err == nil {
		t.Fatal("overwrote reduced output")
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken.gob.gz")
	if err := os.WriteFile(broken, data[:len(data)-6], 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readArtifact(broken); err == nil {
		t.Fatal("accepted missing gzip trailer")
	}
}
