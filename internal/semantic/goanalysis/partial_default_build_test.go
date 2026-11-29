package goanalysis

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// Given a module with an ordinary package, a directory whose only file the
// default build excludes, and a nested module, when the partial file load
// requests all three files, then it loads the ordinary package and the nested
// module's package from that module, and skips the tagged file, as the
// default build does. Nothing is merged into an ad-hoc command-line-arguments
// package.
func TestLoadFilePackagesFollowsTheDefaultBuild(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/partial")
	writeFile(t, root, "alpha/a.go", "package alpha\ntype A struct{}\n")
	writeFile(t, root, "tagged/t.go", "//go:build never\n\npackage main\ntype T struct{}\n")
	writeFile(t, root, "nested/go.mod", "module example.com/nested\n\ngo 1.21\n")
	writeFile(t, root, "nested/n.go", "package nested\ntype N struct{}\n")
	var patterns []string
	for _, name := range []string{"alpha/a.go", "nested/n.go", "tagged/t.go"} {
		patterns = append(patterns, "file="+filepath.Join(root, filepath.FromSlash(name)))
	}
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles}

	pkgs, err := loadFilePackages(cfg, packages.Load, patterns)

	require.NoError(t, err)
	var files []string
	for _, pkg := range pkgs {
		assert.NotEqual(t, "command-line-arguments", pkg.PkgPath, "no ad-hoc package")
		assert.Empty(t, pkg.Errors, pkg.PkgPath)
		for _, file := range pkg.GoFiles {
			rel, err := filepath.Rel(root, file)
			require.NoError(t, err)
			files = append(files, filepath.ToSlash(rel))
		}
	}
	assert.ElementsMatch(t, []string{"alpha/a.go", "nested/n.go"}, files)
}
