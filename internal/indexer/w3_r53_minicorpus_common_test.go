// Disposable R53 minicorpus test support. Not a D26 acceptance test.
package indexer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	w3R53MiniDir    = "testdata/w3-r53-minicorpus"
	w3R53MiniCorpus = "gortex-r53-minicorpus"
	w3R53MiniCommit = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
)

func w3R53MiniFixture(t *testing.T, fixture string) (root, manifest string) {
	t.Helper()
	dir := filepath.Join(w3R53MiniDir, fixture)
	manifest, err := filepath.Abs(filepath.Join(dir, "manifest.json"))
	require.NoError(t, err)
	var spec struct {
		Commit string            `json:"commit"`
		Corpus string            `json:"corpus"`
		Scope  string            `json:"scope"`
		Files  map[string]string `json:"files"`
	}
	w3R53MiniReadJSON(t, manifest, &spec)
	require.Equal(t, w3R53MiniCommit, spec.Commit)
	require.Equal(t, w3R53MiniCorpus, spec.Corpus)
	require.Equal(t, "supported", spec.Scope)
	require.NotEmpty(t, spec.Files)
	root, err = filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	src := os.DirFS(filepath.Join(dir, "src"))
	seen := 0
	require.NoError(t, fs.WalkDir(src, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() || path == ".git" || strings.HasPrefix(path, ".git/") {
			return fmt.Errorf("unexpected fixture input %q", path)
		}
		b, err := fs.ReadFile(src, path)
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(b)) != spec.Files[path] {
			return fmt.Errorf("fixture input digest or path changed: %q", path)
		}
		dest := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		seen++
		return os.WriteFile(dest, b, 0600)
	}))
	require.Equal(t, len(spec.Files), seen, "fixture source inventory")
	return root, manifest
}

func w3R53MiniReadJSON(t *testing.T, path string, dst any) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, dst), "%s", path)
	return b
}
