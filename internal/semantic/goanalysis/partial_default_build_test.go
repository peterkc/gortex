package goanalysis

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

func partialLoadedFiles(t *testing.T, root string, pkgs []*packages.Package) []string {
	t.Helper()
	var files []string
	for _, pkg := range pkgs {
		assert.NotEqual(t, "command-line-arguments", pkg.PkgPath, "no ad-hoc package")
		for _, file := range pkg.GoFiles {
			rel, err := filepath.Rel(root, file)
			require.NoError(t, err)
			files = append(files, filepath.ToSlash(rel))
		}
	}
	return files
}

func partialFilePatterns(root string, names ...string) []string {
	var patterns []string
	for _, name := range names {
		patterns = append(patterns, "file="+filepath.Join(root, filepath.FromSlash(name)))
	}
	return patterns
}

// Given a module with an ordinary package, a directory whose only file the
// default build excludes, a nested module the build includes (a replace
// target) with a package at its root and one below it, and a nested module
// outside the build, when the partial file load requests those files, then it
// loads the ordinary package and both packages of the included nested module
// under the main build list, and skips the tagged file and the other nested
// module, as the default build does. Nothing is merged into an ad-hoc
// command-line-arguments package.
func TestLoadFilePackagesFollowsTheDefaultBuild(t *testing.T) {
	root := resolvedTempDir(t)
	writeFile(t, root, "go.mod", "module example.com/partial\n\ngo 1.21\n\nrequire example.com/nested v0.0.0\n\nreplace example.com/nested => ./nested\n")
	writeFile(t, root, "alpha/a.go", "package alpha\ntype A struct{}\n")
	writeFile(t, root, "tagged/t.go", "//go:build never\n\npackage main\ntype T struct{}\n")
	writeFile(t, root, "nested/go.mod", "module example.com/nested\n\ngo 1.21\n")
	writeFile(t, root, "nested/n.go", "package nested\ntype N struct{}\n")
	writeFile(t, root, "nested/sub/s.go", "package sub\ntype S struct{}\n")
	writeFile(t, root, "loose/go.mod", "module example.com/loose\n\ngo 1.21\n")
	writeFile(t, root, "loose/l.go", "package loose\ntype L struct{}\n")
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles}

	pkgs, err := loadFilePackages(cfg, packages.Load,
		partialFilePatterns(root, "alpha/a.go", "nested/n.go", "nested/sub/s.go", "tagged/t.go", "loose/l.go"), nil)

	require.NoError(t, err)
	var paths []string
	for _, pkg := range pkgs {
		assert.Empty(t, pkg.Errors, pkg.PkgPath)
		paths = append(paths, pkg.PkgPath)
	}
	assert.ElementsMatch(t, []string{"alpha/a.go", "nested/n.go", "nested/sub/s.go"}, partialLoadedFiles(t, root, pkgs))
	assert.ElementsMatch(t, []string{"example.com/partial/alpha", "example.com/nested", "example.com/nested/sub"}, paths)
}

// Given an ordinary package and a nested module whose go.mod cannot be
// parsed, when the partial file load requests a file from each, then the
// ordinary package still loads and the call succeeds; the broken module's
// file gets no package. The main build does not include the broken module,
// so it is never loaded.
func TestLoadFilePackagesSkipsABrokenModuleOutsideTheBuild(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/partial")
	writeFile(t, root, "alpha/a.go", "package alpha\ntype A struct{}\n")
	writeFile(t, root, "broken/go.mod", "this is not a go.mod file\n")
	writeFile(t, root, "broken/b.go", "package broken\ntype B struct{}\n")
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles}

	pkgs, err := loadFilePackages(cfg, packages.Load, partialFilePatterns(root, "alpha/a.go", "broken/b.go"), nil)

	require.NoError(t, err)
	files := partialLoadedFiles(t, root, pkgs)
	assert.Contains(t, files, "alpha/a.go")
	assert.NotContains(t, files, "broken/b.go")
}
