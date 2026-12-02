// B+ test-only site envelope. A site is broader than an edge identity. This
// permits later rekeys at that site; the full keys and winning bytes come from
// native occurrences, committed writer windows and live cuts, not this table.
package indexer

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

const w3BPlusManifest = "efaf8d6819db21a98ce08b19c49326cd0212e96000426d616310d9697a09b83b"
const w3BPlusSiteMax = 32768
const w3BPlusSitesFile = "bplus-writer-sites.ndjson"

type w3BPlusSiteReceipt struct {
	Schema   string          `json:"schema"`
	Manifest string          `json:"manifest_sha256"`
	Sites    []graph.R51Site `json:"sites"`
}

// The per-file duplicate check needs no corpus-wide key table. A foreign
// source can duplicate a key in a different receipt; include its site even on
// first occurrence. The caller refuses a second parse of the same path.
func w3BPlusSelectSites(sites map[graph.R51Site]bool, path, lang string, edges []*graph.Edge) error {
	if len(edges) > 1<<20 {
		return fmt.Errorf("B+ parse edge limit: %q", path)
	}
	seen := make(map[[5]any]bool)
	for _, e := range edges {
		if e == nil {
			continue
		}
		key := [5]any{e.From, e.Kind, e.To, e.FilePath, e.Line}
		if lang == "php" || e.FilePath != path || seen[key] {
			sites[graph.R51Site{File: e.FilePath, Line: e.Line}] = true
			if len(sites) > w3BPlusSiteMax {
				return fmt.Errorf("B+ writer site limit")
			}
		}
		seen[key] = true
	}
	return nil
}

func w3BPlusSiteRow(sites map[graph.R51Site]bool, manifest string) w3BPlusSiteReceipt {
	list := make([]graph.R51Site, 0, len(sites))
	for site := range sites {
		list = append(list, site)
	}
	slices.SortFunc(list, func(a, b graph.R51Site) int {
		if n := cmp.Compare(a.File, b.File); n != 0 {
			return n
		}
		return cmp.Compare(a.Line, b.Line)
	})
	return w3BPlusSiteReceipt{"w3-bplus-writer-sites/v1", manifest, list}
}

func w3BPlusLoadSites(t *testing.T, out, manifest string) (map[graph.R51Site]bool, string) {
	t.Helper()
	file := filepath.Join(filepath.Dir(out), "ORACLE-D72-SELECTED", w3BPlusSitesFile)
	require.Equal(t, file, os.Getenv("W3_BPLUS_WRITER_SITES"))
	f, err := os.Open(file)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	data, err := io.ReadAll(io.LimitReader(f, (4<<20)+1))
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), 4<<20)
	var row w3BPlusSiteReceipt
	require.NoError(t, json.Unmarshal(data, &row))
	require.LessOrEqual(t, len(row.Sites), w3BPlusSiteMax)
	sites := make(map[graph.R51Site]bool, len(row.Sites))
	for _, site := range row.Sites {
		sites[site] = true
	}
	canonical, err := json.Marshal(w3BPlusSiteRow(sites, manifest))
	require.NoError(t, err)
	require.True(t, bytes.Equal(append(canonical, '\n'), data), "foreign/noncanonical B+ site receipt")
	return sites, fmt.Sprintf("%x", sha256.Sum256(data))
}

func TestW3BPlusWriterSiteSelection(t *testing.T) {
	sites := map[graph.R51Site]bool{}
	e := &graph.Edge{From: "f", Kind: graph.EdgeCalls, To: "t", FilePath: "alias", Line: 1}
	require.NoError(t, w3BPlusSelectSites(sites, "alias", "php", []*graph.Edge{e}))
	e2 := *e
	e2.FilePath = "a.go"
	e2.Line = 2
	single := e2
	single.Line = 3
	require.NoError(t, w3BPlusSelectSites(sites, "a.go", "go", []*graph.Edge{&e2, &single, &e2}))
	require.NoError(t, w3BPlusSelectSites(sites, "origin.js", "javascript", []*graph.Edge{&single}))
	require.Equal(t, []graph.R51Site{{File: "a.go", Line: 2}, {File: "a.go", Line: 3}, {File: "alias", Line: 1}}, w3BPlusSiteRow(sites, w3BPlusManifest).Sites)
	require.ErrorContains(t, w3BPlusSelectSites(sites, "over", "go", make([]*graph.Edge, (1<<20)+1)), "edge limit")
}

func TestW3BPlusNativeTypedBatch(t *testing.T) {
	v := []map[string]any{{"codes": []any{int32(204), nil}}, nil}
	t.Setenv("W3_BPLUS_FLOOR", "")
	require.Equal(t, []any{"[]map[string]interface {}", v}, w3K3Typed(v))
	t.Setenv("W3_BPLUS_FLOOR", "1")
	require.Equal(t, w3C5Meta(v), w3K3Typed(v))
	require.NotEqual(t, w3K3Typed(v), w3K3Typed([]any{v[0], v[1]}))
}
