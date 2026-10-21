package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestArtifactPreservesResolverMetadata(t *testing.T) {
	dir, err := os.MkdirTemp(outputBase, "test-artifact-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	a := artifact{Path: "a.go", Blob: "abc", Version: "test", Prefix: "src", Nodes: []*graph.Node{{ID: "a.go::F", Meta: map[string]any{"params": []string{"x"}, "nested": map[string]any{"count": 2}}}}, Edges: []*graph.Edge{{From: "a.go::F", To: "unresolved::F", Kind: graph.EdgeCalls, Meta: map[string]any{"receiver": "T", "args": []any{"x", 3}}}}}
	path := filepath.Join(dir, "file.gob.gz")
	raw, compressed, err := writeArtifact(path, a)
	if err != nil {
		t.Fatal(err)
	}
	if raw == 0 || compressed == 0 {
		t.Fatal("empty artifact size")
	}
	got, err := readArtifact(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, a) {
		t.Fatalf("artifact changed metadata: got %#v, want %#v", got, a)
	}
	if _, _, err := writeArtifact(path, a); err == nil {
		t.Fatal("repeated write overwrote artifact")
	}
	after, err := readArtifact(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, a) {
		t.Fatal("rejected write changed existing artifact")
	}
}

func TestPrefixPreservesUnresolvedTargets(t *testing.T) {
	r := &parser.ExtractionResult{Nodes: []*graph.Node{{ID: "a.go::F", FilePath: "a.go"}}, Edges: []*graph.Edge{{From: "a.go::F", To: "unresolved::F", FilePath: "a.go"}, {From: "a.go::F", To: "a.go::G", FilePath: "a.go"}}}
	applyPrefix(r, "src")
	if r.Nodes[0].ID != "src/a.go::F" || r.Nodes[0].RepoPrefix != "src" || r.Nodes[0].FilePath != "src/a.go" {
		t.Fatalf("node prefix: %+v", r.Nodes[0])
	}
	if r.Edges[0].To != "unresolved::F" || r.Edges[1].To != "src/a.go::G" {
		t.Fatalf("edge prefixes: %+v", r.Edges)
	}
}

func TestIdentityIgnoresOriginButKeepsLocation(t *testing.T) {
	a := graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1, Origin: "ast_inferred"}
	b := a
	b.Origin = "ast_resolved"
	if identity(&a) != identity(&b) {
		t.Fatal("origin entered comparison identity")
	}
	b.Line = 2
	if identity(&a) == identity(&b) {
		t.Fatal("line omitted from identity")
	}
}

func TestOutputBoundary(t *testing.T) {
	if err := outputPath(outputBase + "/test-valid"); err != nil {
		t.Fatal(err)
	}
	if err := outputPath("/tmp/gxh/source-write"); err == nil {
		t.Fatal("accepted output outside experiment")
	}
	dir, err := os.MkdirTemp(outputBase, "test-symlink-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	link := filepath.Join(dir, "link")
	if err := os.Symlink(outputBase, link); err != nil {
		t.Fatal(err)
	}
	if err := outputPath(filepath.Join(link, "escape")); err == nil {
		t.Fatal("accepted symlink parent")
	}
}
