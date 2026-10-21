package resolver

import (
	"iter"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

// Keep candidate order explicit, including in the no-index scan.
type orderedImportFileStore struct {
	graph.Store
	files []graph.FileNodeIdentity
}

func (s orderedImportFileStore) FileNodeIdentitiesSeq(_ []string) iter.Seq[graph.FileNodeIdentity] {
	return func(yield func(graph.FileNodeIdentity) bool) {
		for _, file := range s.files {
			if !yield(file) {
				return
			}
		}
	}
}

func sameRepoImportFixture(importPath, mode string) (*Resolver, *graph.Edge) {
	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "src/main.go", Kind: graph.KindFile, Name: "main.go",
		FilePath: "src/main.go", Language: "go", RepoPrefix: "src",
	})
	files := []graph.FileNodeIdentity{
		{ID: "src/a/config/config.go", FilePath: "src/a/config/config.go", RepoPrefix: "src"},
		{ID: "src/b/config/config.go", FilePath: "src/b/config/config.go", RepoPrefix: "src"},
	}
	for _, file := range files {
		g.AddNode(&graph.Node{
			ID: file.ID, Kind: graph.KindFile, Name: "config.go",
			FilePath: file.FilePath, Language: "go", RepoPrefix: file.RepoPrefix,
		})
	}
	r := New(orderedImportFileStore{Store: g, files: files})
	switch mode {
	case "dir-index":
		r.dirIndex = map[string][]graph.FileNodeIdentity{importPath: files}
	case "last-dir-index":
		r.dirIndex = map[string][]graph.FileNodeIdentity{}
		r.lastDirIndex = map[string][]graph.FileNodeIdentity{"config": files}
	}
	e := &graph.Edge{
		From: "src/main.go", To: "unresolved::import::" + importPath,
		Kind: graph.EdgeImports, FilePath: "src/main.go", Line: 3,
	}
	return r, e
}

func TestResolveImportSameRepoPrefersMatchingPath(t *testing.T) {
	for _, mode := range []string{"dir-index", "last-dir-index", "full-scan"} {
		t.Run(mode, func(t *testing.T) {
			const importPath = "example.com/module/b/config"
			r, e := sameRepoImportFixture(importPath, mode)
			stats := &ResolveStats{}
			r.resolveImport(e, importPath, stats)
			assert.Equal(t, "src/b/config/config.go", e.To)
			assert.Equal(t, 1, stats.Resolved)
		})
	}
}

func TestResolveImportSameRepoNoMatchKeepsToday(t *testing.T) {
	for _, mode := range []string{"dir-index", "last-dir-index", "full-scan"} {
		t.Run(mode, func(t *testing.T) {
			const importPath = "example.com/module/c/config"
			r, e := sameRepoImportFixture(importPath, mode)
			stats := &ResolveStats{}
			r.resolveImport(e, importPath, stats)
			assert.Equal(t, "src/a/config/config.go", e.To, "keep the first candidate when no folder matches")
			assert.Equal(t, 1, stats.Resolved)
		})
	}
}

func TestResolveImportGoDepNotBoundToLocalFolder(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "src/main.go", Kind: graph.KindFile, Name: "main.go",
		FilePath: "src/main.go", Language: "go", RepoPrefix: "src",
	})
	g.AddNode(&graph.Node{
		ID: "src/internal/mcp/mcp.go", Kind: graph.KindFile, Name: "mcp.go",
		FilePath: "src/internal/mcp/mcp.go", Language: "go", RepoPrefix: "src",
	})
	addDepNode(t, g, "src", "github.com/mark3labs/mcp-go")
	e := &graph.Edge{
		From: "src/main.go", To: "unresolved::import::github.com/mark3labs/mcp-go/mcp",
		Kind: graph.EdgeImports, FilePath: "src/main.go", Line: 3,
	}
	g.AddEdge(e)

	stats := New(g).ResolveAll()

	assert.Equal(t, "dep::github.com/mark3labs/mcp-go", e.To)
	assert.Equal(t, 1, stats.Resolved)
}

func TestResolveImportGoStdlibNotBoundToLocalFolder(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "src/main.go", Kind: graph.KindFile, Name: "main.go",
		FilePath: "src/main.go", Language: "go", RepoPrefix: "src",
	})
	g.AddNode(&graph.Node{
		ID: "src/internal/sql/sql.go", Kind: graph.KindFile, Name: "sql.go",
		FilePath: "src/internal/sql/sql.go", Language: "go", RepoPrefix: "src",
	})
	e := &graph.Edge{
		From: "src/main.go", To: "unresolved::import::database/sql",
		Kind: graph.EdgeImports, FilePath: "src/main.go", Line: 3,
	}
	g.AddEdge(e)

	stats := New(g).ResolveAll()

	assert.Equal(t, "external::database/sql", e.To)
	assert.Equal(t, 0, stats.Resolved)
	assert.Equal(t, 1, stats.External)
}
