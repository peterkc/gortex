// Disposable R53 P2 observer. It does not change the native codec.
package indexer

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const (
	w3P2Corpus   = "gortex-r53-priority-p2"
	w3P2Marker   = "r53-priority-p2"
	w3P2Fixture  = "testdata/w3-r53-priority-p2/augment"
	w3P2Manifest = "ab9ea506584cbad0f3428efa87fee48d4906bf024ea9ae896b24c07b92bcc29f"
	w3P2Source   = "internal/eval/http_handler.go"
	w3P2Owner    = w3P2Source + "::Handler.handleAugment"
	w3P2Route    = "http::POST::/v1/augment"
	w3P2Line     = 27
)

// Entries retain the native [family, full key, value] row format. Index 0 is
// the identity node, then provides and handles_route, in that order.
type w3P2Triple [3][3]json.RawMessage

type w3P2Observation struct {
	Prewrite         w3P2Triple `json:"prewrite"`
	Stored           w3P2Triple `json:"stored"`
	Publication      w3P2Triple `json:"publication"`
	PublicationTyped w3P2Triple `json:"publication_typed"`
}

func TestW3R53P2Native(t *testing.T) {
	root, manifest := w3P2Input(t)
	archive := t.TempDir()
	dir := filepath.Join(archive, "augment")
	require.NoError(t, os.Mkdir(dir, 0700))
	w3P2Copy(t, dir, "manifest.json", manifest)
	exe, err := os.Executable()
	require.NoError(t, err)
	binary := []byte(w3NativeDigest(t, exe) + "  " + exe + "\n")
	for _, arm := range []struct{ name, route string }{{"ORACLE-SHADOW", "shadow"}, {"ORACLE-DIRECT", "direct"}} {
		t.Run(arm.name, func(t *testing.T) {
			out := t.TempDir()
			t.Setenv("W3_ROOT", root)
			t.Setenv("W3_OUT", out)
			t.Setenv("W3_MANIFEST", manifest)
			t.Setenv("W3_CORPUS", w3P2Corpus)
			t.Setenv("W3_SCOPE", "supported")
			t.Setenv("W3_PROFILE", "full")
			t.Setenv("W3_BPLUS_SMALL_FIXTURE", w3P2Marker)
			t.Setenv("W3_NATIVE_PATH", arm.route)
			for _, key := range []string{"W3_BPLUS_FLOOR", "W3_NATIVE_K3", "W3_R51_CL", "W3_R51_LINEAGE_LIMITS", "W3_BPLUS_WRITER_SITES", "W3_PROFILE_FORMAT_CONTROL", "W3_PROFILE_QUERIES"} {
				t.Setenv(key, "")
			}
			w3NativeLanguageProjection(t, true) // IndexCtx, checkpoint, scan, and close.
			w3P2Receipts(t, dir, out, arm.name, arm.route)

			prewrite := w3P2ReadTriple(t, filepath.Join(out, "c5-native-raw.ndjson"))
			for i, row := range prewrite {
				var pair []json.RawMessage
				require.NoError(t, json.Unmarshal(row[2], &pair))
				require.Len(t, pair, 2)
				container := "contract_owner_meta"
				if i == 0 {
					container = "contract_meta"
				}
				status := w3P2TypedField(t, w3P2TypedField(t, pair[1], container), "status_codes")
				require.JSONEq(t, `["[]int",[200,400]]`, string(status), "typed producer for %s", row[1])
			}
			live := w3P2ReadTriple(t, filepath.Join(out, "publication.ndjson"))
			dbPath := filepath.Join(out, "native.sqlite")
			stored := w3P2Stored(t, dbPath, live)
			publication, typed := w3P2Reopen(t, dbPath)
			require.Equal(t, live, publication, "reopened Store did not reproduce live publication")
			// Keep real rows even if the observed codec result disproves P2.
			rows, err := json.Marshal(w3P2Observation{prewrite, stored, publication, typed})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".json"), append(rows, '\n'), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".binary.sha256"), binary, 0600))
		})
	}
	if !t.Failed() {
		w3BPlusSmallArchive(t, archive)
	}
}

func w3P2Input(t *testing.T) (string, string) {
	t.Helper()
	manifest, err := filepath.Abs(filepath.Join(w3P2Fixture, "manifest.json"))
	require.NoError(t, err)
	require.Equal(t, w3P2Manifest, w3NativeDigest(t, manifest))
	b, err := os.ReadFile(manifest)
	require.NoError(t, err)
	var spec w3NativeManifest
	require.NoError(t, json.Unmarshal(b, &spec))
	require.Len(t, spec.Files, 2)
	require.Contains(t, spec.Files, "go.mod")
	require.Contains(t, spec.Files, w3P2Source)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	src := os.DirFS(filepath.Join(w3P2Fixture, "src"))
	seen := 0
	require.NoError(t, fs.WalkDir(src, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() || spec.Files[path] == "" {
			return fmt.Errorf("foreign P2 fixture input %q", path)
		}
		body, err := fs.ReadFile(src, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		seen++
		return os.WriteFile(dest, body, 0600)
	}))
	require.Equal(t, len(spec.Files), seen, "P2 fixture inventory")
	for path, want := range spec.Files {
		require.Equal(t, want, w3NativeDigest(t, filepath.Join(root, filepath.FromSlash(path))), path)
	}
	return root, manifest
}

func w3P2Receipts(t *testing.T, dir, out, arm, route string) {
	t.Helper()
	receipt := w3P2Copy(t, dir, arm+".native-receipt.json", filepath.Join(out, "native-receipt.json"))
	var actual struct {
		ManifestSHA   string `json:"manifest_sha256"`
		RequestedPath string `json:"requested_path"`
		Shadow        *bool  `json:"shadow"`
		DrainedEdges  *int   `json:"drained_edges"`
		Streams       map[string]struct {
			SHA256 string `json:"sha256"`
			Rows   int    `json:"rows"`
		} `json:"streams"`
	}
	require.NoError(t, json.Unmarshal(receipt, &actual))
	require.Equal(t, w3P2Manifest, actual.ManifestSHA)
	require.Equal(t, route, actual.RequestedPath)
	require.NotNil(t, actual.Shadow)
	require.NotNil(t, actual.DrainedEdges)
	require.Equal(t, route == "shadow", *actual.Shadow)
	if *actual.Shadow {
		require.Positive(t, *actual.DrainedEdges)
	} else {
		require.Zero(t, *actual.DrainedEdges)
	}
	for _, stream := range []string{"accepted-inputs", "c5-native-raw", "publication"} {
		require.Equal(t, actual.Streams[stream].SHA256, w3NativeDigest(t, filepath.Join(out, stream+".ndjson")))
		require.Positive(t, actual.Streams[stream].Rows)
	}
	accepted := w3P2Copy(t, dir, arm+".accepted-inputs.ndjson", filepath.Join(out, "accepted-inputs.ndjson"))
	manifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	require.NoError(t, err)
	var spec w3NativeManifest
	require.NoError(t, json.Unmarshal(manifest, &spec))
	dec := json.NewDecoder(bytes.NewReader(accepted))
	seen := make(map[string]string)
	for {
		var row []string
		err := dec.Decode(&row)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.Len(t, row, 3)
		require.Equal(t, "file", row[0])
		require.NotContains(t, seen, row[1])
		require.Contains(t, spec.Files, row[1])
		require.Equal(t, spec.Files[row[1]], row[2])
		seen[row[1]] = row[2]
	}
	require.Equal(t, spec.Files[w3P2Source], seen[w3P2Source], "route source not accepted")
}

func w3P2Copy(t *testing.T, dir, name, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), b, 0600))
	return b
}

func w3P2ReadTriple(t *testing.T, path string) w3P2Triple {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	dec := json.NewDecoder(f)
	var out w3P2Triple
	for {
		var row []json.RawMessage
		err := dec.Decode(&row)
		if err == io.EOF {
			break
		}
		require.NoError(t, err, path)
		require.Len(t, row, 3, path)
		w3P2Record(t, &out, [3]json.RawMessage(row))
	}
	for _, row := range out {
		require.NotEmpty(t, row[1], "P2 route or owner row absent: %s", path)
	}
	return out
}

func w3P2Record(t *testing.T, out *w3P2Triple, row [3]json.RawMessage) {
	t.Helper()
	slot := 0
	switch string(row[0]) {
	case `"N"`:
		if string(row[1]) != `"`+w3P2Route+`"` {
			return
		}
	case `"E"`:
		var key []json.RawMessage
		require.NoError(t, json.Unmarshal(row[1], &key))
		require.Len(t, key, 5)
		if string(key[2]) != `"`+w3P2Route+`"` {
			return
		}
		switch string(key[1]) {
		case `"provides"`:
			slot = 1
		case `"handles_route"`:
			slot = 2
		default:
			return
		}
		require.Equal(t, fmt.Sprintf(`[%q,%s,%q,%q,%d]`, w3P2Owner, key[1], w3P2Route, w3P2Source, w3P2Line), string(row[1]), "wrong route owner")
	default:
		return // C5 also records its batch header.
	}
	require.Empty(t, out[slot][1], "duplicate P2 row: %s", row[1])
	out[slot] = row
}

func w3P2TypedField(t *testing.T, typed json.RawMessage, field string) json.RawMessage {
	t.Helper()
	var parts []json.RawMessage
	require.NoError(t, json.Unmarshal(typed, &parts))
	require.Len(t, parts, 3)
	require.Equal(t, fmt.Sprintf("%q", fmt.Sprintf("%T", map[string]any{})), string(parts[0]))
	require.Equal(t, "false", string(parts[1]), "typed map is nil")
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(parts[2], &fields))
	require.Contains(t, fields, field)
	return fields[field]
}

// Read the exact physical BLOB from the closed writer's database, before
// the reopened Store scan. The full primary keys pin generation zero.
func w3P2Stored(t *testing.T, path string, live w3P2Triple) w3P2Triple {
	t.Helper()
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	var out w3P2Triple
	for i, row := range live {
		var query *sql.Row
		if i == 0 {
			query = db.QueryRowContext(t.Context(), `SELECT view_gen,typeof(meta),meta FROM nodes WHERE id=? AND view_gen=0`, w3P2Route)
		} else {
			kind := [...]string{"", "provides", "handles_route"}[i]
			query = db.QueryRowContext(t.Context(), `SELECT view_gen,typeof(meta),meta FROM edges
				WHERE from_id=? AND kind=? AND to_id=? AND file_path=? AND line=? AND view_gen=0`,
				w3P2Owner, kind, w3P2Route, w3P2Source, w3P2Line)
		}
		var gen int64
		var sqliteType string
		var blob []byte
		require.NoError(t, query.Scan(&gen, &sqliteType, &blob), "physical row %s", row[1])
		require.Equal(t, "blob", sqliteType, "physical row %s", row[1])
		require.NotEmpty(t, blob, "physical row %s", row[1])
		out[i] = row
		out[i][2], err = json.Marshal(map[string]any{
			"view_gen": gen, "sqlite_type": sqliteType, "meta_blob_base64": blob,
		})
		require.NoError(t, err)
	}
	return out
}

func w3P2Reopen(t *testing.T, path string) (w3P2Triple, w3P2Triple) {
	t.Helper()
	g, err := store_sqlite.Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, g.Close()) }()
	var rows, typed w3P2Triple
	emit := func(family string, key, value any, meta map[string]any) {
		var row [3]json.RawMessage
		for i, field := range [...]any{family, key, value} {
			b, err := json.Marshal(field)
			require.NoError(t, err)
			row[i] = b
		}
		w3P2Record(t, &rows, row)
		b, err := json.Marshal(w3C5Meta(meta))
		require.NoError(t, err)
		row[2] = b
		w3P2Record(t, &typed, row)
	}
	require.NoError(t, g.W3ProjectionVisit(func(n *graph.Node) {
		if n.ID == w3P2Route {
			require.Equal(t, graph.KindContract, n.Kind)
			require.Equal(t, w3P2Source, n.FilePath)
			require.Equal(t, w3P2Owner, n.Meta["symbol_id"])
			emit("N", n.ID, n, n.Meta)
		}
	}, func(e *graph.Edge) {
		if e.To == w3P2Route && (e.Kind == graph.EdgeProvides || e.Kind == graph.EdgeHandlesRoute) {
			emit("E", w3NativeEdgeKey(e), w3NativeEdgeValue(e), e.Meta)
		}
	}))
	return rows, typed
}
