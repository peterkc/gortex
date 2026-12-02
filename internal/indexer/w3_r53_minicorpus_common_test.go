// Disposable R53 minicorpus test support. Not a D26 acceptance test.
package indexer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	w3R53MiniDir    = "testdata/w3-r53-minicorpus"
	w3R53MiniCorpus = "gortex-r53-minicorpus"
	w3R53MiniCommit = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
)

var w3R53MiniCuts = []string{"raw-admission", "after-main", "publication"}

type w3R53MiniSite struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Line int    `json:"line"`
	Kind string `json:"kind"`
}

type w3R53MiniObservation struct {
	Site w3R53MiniSite     `json:"site"`
	Cut  string            `json:"cut"`
	Rows []json.RawMessage `json:"rows"`
}

func w3R53MiniFixtureNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(w3R53MiniDir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		require.True(t, entry.IsDir(), "unexpected fixture entry %q", entry.Name())
		names = append(names, entry.Name())
	}
	require.NotEmpty(t, names)
	return names
}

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

// Both observers write [family, full key, logical value]. Keep whole edge
// payloads and multiplicity, including null metadata and confidence bits.
// Raw means the surviving raw graph in both arms, not the parser's offers.
func w3R53MiniProject(t *testing.T, fixture string, cuts map[string]string) []w3R53MiniObservation {
	t.Helper()
	var sites []w3R53MiniSite
	w3R53MiniReadJSON(t, filepath.Join(w3R53MiniDir, fixture, "sites.json"), &sites)
	require.NotEmpty(t, sites)
	seen := make(map[w3R53MiniSite]bool, len(sites))
	for _, site := range sites {
		require.NotEmpty(t, site.Name)
		require.True(t, fs.ValidPath(site.Path))
		require.Positive(t, site.Line)
		require.NotEmpty(t, site.Kind)
		require.False(t, seen[site], "duplicate site: %+v", site)
		seen[site] = true
	}
	require.Len(t, cuts, len(w3R53MiniCuts))
	var out []w3R53MiniObservation
	for _, cut := range w3R53MiniCuts {
		start := len(out)
		for _, site := range sites {
			out = append(out, w3R53MiniObservation{Site: site, Cut: cut, Rows: []json.RawMessage{}})
		}
		rows := w3R53MiniReadCut(t, cuts[cut], out[start:])
		require.Positive(t, rows, "empty capture stream: %s", cut)
		for i := start; i < len(out); i++ {
			slices.SortFunc(out[i].Rows, func(a, b json.RawMessage) int {
				return strings.Compare(string(a), string(b))
			})
		}
	}
	return out
}

func w3R53MiniReadCut(t *testing.T, path string, observations []w3R53MiniObservation) int {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	dec := json.NewDecoder(f)
	count := 0
	for {
		var row []json.RawMessage
		if err := dec.Decode(&row); err == io.EOF {
			return count
		} else {
			require.NoError(t, err, "%s row %d", path, count+1)
		}
		require.Len(t, row, 3, "%s row %d", path, count+1)
		count++
		if string(row[0]) != `"E"` {
			continue
		}
		var key []json.RawMessage
		require.NoError(t, json.Unmarshal(row[1], &key))
		require.Len(t, key, 5)
		var kind, file string
		var line int
		require.NoError(t, json.Unmarshal(key[1], &kind))
		require.NoError(t, json.Unmarshal(key[3], &file))
		require.NoError(t, json.Unmarshal(key[4], &line))
		for i := range observations {
			site := observations[i].Site
			if kind != site.Kind || file != site.Path || line != site.Line {
				continue
			}
			d := json.NewDecoder(strings.NewReader(string(row[2])))
			d.UseNumber() // Confidence bits must not round through float64.
			var payload map[string]any
			require.NoError(t, d.Decode(&payload))
			require.Contains(t, payload, "confidence_bits")
			require.Contains(t, payload, "meta")
			require.Equal(t, file, payload["file_path"])
			require.Equal(t, kind, payload["kind"])
			require.Equal(t, json.Number(fmt.Sprint(line)), payload["line"])
			for i, field := range map[int]string{0: "from", 2: "to"} {
				var id string
				require.NoError(t, json.Unmarshal(key[i], &id))
				require.Equal(t, id, payload[field])
			}
			canonical, err := json.Marshal(payload)
			require.NoError(t, err)
			observations[i].Rows = append(observations[i].Rows, canonical)
		}
	}
}
