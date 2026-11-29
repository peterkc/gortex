package store_pebble

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The Pebble store runs without a SQLite driver: no non-test file of this
// package or of a module package it imports, directly or not, imports
// modernc.org/sqlite. Build constraints are ignored, so a file for any
// platform counts. Packages outside the module are not walked.
func TestPebbleStoreImportsNoSQLiteDriver(t *testing.T) {
	const module = "github.com/zzet/gortex"
	root := filepath.Join("..", "..", "..")
	_, err := os.Stat(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	fset := token.NewFileSet()
	seen := map[string]bool{}
	queue := []string{module + "/internal/graph/store_pebble"}
	for len(queue) > 0 {
		pkg := queue[0]
		queue = queue[1:]
		if seen[pkg] {
			continue
		}
		seen[pkg] = true
		files, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(pkg, module+"/")), "*.go"))
		require.NoError(t, err)
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
			require.NoError(t, err)
			for _, imp := range parsed.Imports {
				path, err := strconv.Unquote(imp.Path.Value)
				require.NoError(t, err)
				if path == "modernc.org/sqlite" || strings.HasPrefix(path, "modernc.org/sqlite/") {
					t.Errorf("%s imports %s", filepath.ToSlash(file), path)
				}
				if strings.HasPrefix(path, module+"/") {
					queue = append(queue, path)
				}
			}
		}
	}
	require.Greater(t, len(seen), 1)
}
