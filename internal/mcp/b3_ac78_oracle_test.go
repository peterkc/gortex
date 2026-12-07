package mcp

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

//go:embed testdata/b3ac78
var ac78Data embed.FS

const ac78DataDir = "testdata/b3ac78/"

type ac78Source struct {
	SHA256    string `json:"sha256"`
	Size      int    `json:"size"`
	Language  string `json:"language"`
	Selection string `json:"selection"`
}

type ac78Node struct {
	graph.Node
	Meta map[string]any `json:"meta"`
}

type ac78Edge struct {
	graph.Edge
	Meta           map[string]any `json:"meta"`
	ConfidenceBits string         `json:"confidence_bits"`
}

type ac78RawWinner struct {
	File         string          `json:"file"`
	SourceSHA256 string          `json:"source_sha256"`
	Row          json.RawMessage `json:"row"`
	RowSHA256    string          `json:"row_sha256"`
}

type ac78Capture struct {
	store  graph.Store
	idx    *indexer.Indexer
	search search.Backend
	replay func() graph.Store
}

type ac78Hypothesis struct {
	Name     string `json:"name"`
	Expected any    `json:"expected"`
	Observed any    `json:"observed"`
	Pass     bool   `json:"pass"`
}

type ac78Checks []ac78Hypothesis

func (c *ac78Checks) record(t *testing.T, name string, expected, observed any, pass bool) {
	t.Helper()
	*c = append(*c, ac78Hypothesis{name, expected, observed, pass})
	t.Logf("%s: expected=%+v observed=%+v pass=%t", name, expected, observed, pass)
}

func (c *ac78Checks) equal(t *testing.T, name string, expected, observed any) {
	t.Helper()
	c.record(t, name, expected, observed, reflect.DeepEqual(expected, observed))
}

func TestB3AC78Oracle(t *testing.T) {
	out := os.Getenv("GORTEX_CI_EVIDENCE_DIR")
	if out != "" {
		require.True(t, filepath.IsAbs(out), "GORTEX_CI_EVIDENCE_DIR must be absolute")
		entries, err := os.ReadDir(out)
		require.NoError(t, err)
		require.Empty(t, entries, "GORTEX_CI_EVIDENCE_DIR must be empty")
	}
	manifestBytes, err := ac78Data.ReadFile(ac78DataDir + "MANIFEST.json")
	require.NoError(t, err)
	sourceBytes, err := ac78Data.ReadFile(ac78DataDir + "sources.json")
	require.NoError(t, err)
	var manifest map[string]ac78Source
	var sources map[string]string
	require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
	require.NoError(t, json.Unmarshal(sourceBytes, &sources))
	require.Len(t, sources, 5)
	require.Len(t, manifest, len(sources))
	for path, text := range sources {
		require.True(t, fs.ValidPath(path) && path != "." && !strings.Contains(path, "\\"), "invalid source path %q", path)
		entry, ok := manifest[path]
		require.True(t, ok, "missing manifest entry for %s", path)
		require.Equal(t, entry.SHA256, ac78Digest([]byte(text)), path)
		require.Equal(t, entry.Size, len(text), path)
		if path == "z.go" {
			require.Equal(t, "go/supported", entry.Language+"/"+entry.Selection)
		} else {
			require.True(t, strings.HasSuffix(path, ".py"), path)
			require.Equal(t, "python/held", entry.Language+"/"+entry.Selection)
		}
	}
	require.Contains(t, manifest, "z.go")

	evidence := map[string][]byte{"capture/input-manifest.json": manifestBytes}
	var checks ac78Checks
	full := ac78Index(t, sources, manifest, "full", evidence, &checks)
	selected := ac78Index(t, sources, manifest, "selected", evidence, &checks)
	ac78Replies(t, full, selected, evidence, &checks)
	bindings, err := json.Marshal(ac78TypeBindings(sources["z.go"]))
	require.NoError(t, err)
	evidence["capture/full/types-bindings.json"] = append(bindings, '\n')
	records, err := json.Marshal(checks)
	require.NoError(t, err)
	evidence["checks/hypotheses.json"] = append(records, '\n')

	list, err := ac78Data.ReadFile(ac78DataDir + "evidence.txt")
	require.NoError(t, err)
	names := strings.Fields(string(list))
	require.Len(t, evidence, len(names))
	seen := make(map[string]bool)
	for _, name := range names {
		require.True(t, fs.ValidPath(name) && name != "." && !strings.Contains(name, "\\"), name)
		require.Contains(t, evidence, name)
		require.False(t, seen[name], "duplicate evidence entry %s", name)
		seen[name] = true
	}
	if out != "" {
		for _, name := range names {
			dest := filepath.Join(out, filepath.FromSlash(name))
			require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o700))
			require.NoError(t, os.WriteFile(dest, evidence[name], 0o600))
		}
	}
	for _, check := range checks {
		if !check.Pass {
			t.Errorf("hypothesis %s: expected=%+v observed=%+v", check.Name, check.Expected, check.Observed)
		}
	}
}

func ac78Digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func ac78Open(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func ac78NewIndexer(g graph.Store) *indexer.Indexer {
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	return indexer.New(g, reg, config.IndexConfig{Languages: []string{"go", "python"}, Workers: 1}, zap.NewNop())
}

func ac78Index(t *testing.T, sources map[string]string, manifest map[string]ac78Source, arm string, evidence map[string][]byte, checks *ac78Checks) ac78Capture {
	t.Helper()
	root := t.TempDir()
	ingested := make(map[string]ac78Source)
	for path, text := range sources {
		entry := manifest[path]
		if arm == "selected" && entry.Selection == "held" {
			continue
		}
		dest := filepath.Join(root, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o700))
		require.NoError(t, os.WriteFile(dest, []byte(text), 0o600))
		b, err := os.ReadFile(dest)
		require.NoError(t, err)
		require.Equal(t, entry.SHA256, ac78Digest(b), path)
		ingested[path] = entry
	}
	store := ac78Open(t)
	idx := ac78NewIndexer(store)
	ctx := t.Context()
	var cut *ac78ParseCut
	if arm == "full" {
		cut = &ac78ParseCut{idx: idx, manifest: ingested}
		ctx = progress.WithReporter(ctx, cut)
	}
	result, err := idx.IndexCtx(ctx, root)
	require.NoError(t, err, arm)
	require.NotNil(t, result)
	checks.record(t, arm+"/index-result-errors", "none", result.Errors, len(result.Errors) == 0)
	parseErrors := idx.ParseErrors()
	checks.record(t, arm+"/parse-errors", "none", parseErrors, len(parseErrors) == 0)
	checks.equal(t, arm+"/indexed-file-count", len(ingested), result.FileCount)
	if cut != nil {
		require.NoError(t, cut.err)
		checks.equal(t, "full/raw-parse-cut-hits", 1, cut.hits)
		checks.record(t, "full/raw-parse-cut-rows", "at least one", len(cut.rows), len(cut.rows) > 0)
		for _, file := range slices.Sorted(maps.Keys(ingested)) {
			if ingested[file].Selection == "held" {
				checks.equal(t, "full/raw-file/"+file, "python", cut.files[file])
			}
		}
		evidence["capture/full/raw-declarations.ndjson"] = ac78NDJSON(cut.rows)
	}
	nodes, edges := store.AllNodes(), store.AllEdges()
	checks.equal(t, arm+"/node-count", store.NodeCount(), len(nodes))
	checks.equal(t, arm+"/edge-count", store.EdgeCount(), len(edges))
	found := make(map[string]string)
	for _, n := range nodes {
		if n.Kind == graph.KindFile {
			found[n.FilePath] = n.Language
		}
	}
	expectedFiles := make(map[string]string, len(ingested))
	for path, entry := range ingested {
		expectedFiles[path] = entry.Language
	}
	checks.equal(t, arm+"/publication-files", expectedFiles, found)
	for _, site := range ac78NativeSites {
		targets := ac78CallTargets(edges, site.line)
		checks.equal(t, fmt.Sprintf("%s/publication-call-line-%d", arm, site.line), []string{site.target}, targets)
	}
	stream, err := ac78GraphNDJSON(nodes, edges)
	require.NoError(t, err)
	evidence["capture/"+arm+"/graph.ndjson"] = stream
	b, err := json.Marshal(ingested)
	require.NoError(t, err)
	evidence["capture/"+arm+"/inputs.json"] = append(b, '\n')
	return ac78Capture{store: store, idx: idx, search: idx.Search()}
}

// Indexer reports the final parsing tick synchronously after it joins the
// parse workers and flushes their writes, but before any relation resolution.
// The first worker tick is 1/5, so it cannot match this cut on the full fixture.
type ac78ParseCut struct {
	idx      *indexer.Indexer
	manifest map[string]ac78Source
	hits     int
	rows     [][]byte
	files    map[string]string
	err      error
}

func (c *ac78ParseCut) Report(stage string, current, total int) {
	if stage != "parsing" || current != len(c.manifest) || total != current {
		return
	}
	c.hits++
	c.rows, c.files, c.err = ac78RawRows(c.idx.Graph(), c.manifest)
}

func ac78RawRows(g graph.Store, manifest map[string]ac78Source) ([][]byte, map[string]string, error) {
	owner := make(map[string]string)
	files := make(map[string]string)
	var rows [][]byte
	emit := func(file string, row []byte, err error) error {
		if err != nil {
			return err
		}
		b, err := json.Marshal(ac78RawWinner{file, manifest[file].SHA256, row, ac78Digest(row)})
		if err == nil {
			rows = append(rows, b)
		}
		return err
	}
	for _, n := range g.AllNodes() {
		if manifest[n.FilePath].Selection != "held" {
			continue
		}
		if n.Kind == graph.KindFile {
			files[n.FilePath] = n.Language
		}
		owner[n.ID] = n.FilePath
		row, err := ac78NodeRow(n)
		if err := emit(n.FilePath, row, err); err != nil {
			return nil, nil, err
		}
	}
	for _, e := range g.AllEdges() {
		if e.Kind != graph.EdgeDefines && e.Kind != graph.EdgeContains {
			continue
		}
		file := owner[e.From]
		if file == "" || owner[e.To] != file {
			continue
		}
		row, err := ac78EdgeRow(e)
		if err := emit(file, row, err); err != nil {
			return nil, nil, err
		}
	}
	return rows, files, nil
}

func ac78NodeRow(n *graph.Node) ([]byte, error) {
	return json.Marshal([3]any{"N", n.ID, ac78Node{Node: *n, Meta: n.Meta}})
}

func ac78EdgeKey(e *graph.Edge) [5]any {
	return [5]any{e.From, e.Kind, e.To, e.FilePath, e.Line}
}

func ac78EdgeRow(e *graph.Edge) ([]byte, error) {
	return json.Marshal([3]any{"E", ac78EdgeKey(e), ac78Edge{
		Edge: *e, Meta: e.Meta, ConfidenceBits: fmt.Sprintf("%016x", math.Float64bits(e.Confidence)),
	}})
}

func ac78GraphNDJSON(nodes []*graph.Node, edges []*graph.Edge) ([]byte, error) {
	rows := make([][]byte, 0, len(nodes)+len(edges))
	for _, n := range nodes {
		b, err := ac78NodeRow(n)
		if err != nil {
			return nil, err
		}
		rows = append(rows, b)
	}
	for _, e := range edges {
		b, err := ac78EdgeRow(e)
		if err != nil {
			return nil, err
		}
		rows = append(rows, b)
	}
	return ac78NDJSON(rows), nil
}

func ac78NDJSON(rows [][]byte) []byte {
	if len(rows) == 0 {
		return nil
	}
	slices.SortFunc(rows, bytes.Compare)
	return append(bytes.Join(rows, []byte{'\n'}), '\n')
}

var _ progress.Reporter = (*ac78ParseCut)(nil)
