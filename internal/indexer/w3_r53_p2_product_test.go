// Disposable R53 P2 fixture. This does not change Product behavior.
package indexer

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	w3P2Corpus   = "gortex-r53-priority-p2"
	w3P2D26      = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
	w3P2Fixture  = "testdata/w3-r53-priority-p2/augment"
	w3P2Native   = "testdata/w3-r53-priority-p2-native"
	w3P2Transfer = "4adba46e06079e2918d78bce42be79bd3b25b58085f528696a9f2009f0c75e95"
	w3P2Manifest = "ab9ea506584cbad0f3428efa87fee48d4906bf024ea9ae896b24c07b92bcc29f"
	w3P2Source   = "internal/eval/http_handler.go"
	w3P2Owner    = w3P2Source + "::Handler.handleAugment"
	w3P2Route    = "http::POST::/v1/augment"
	w3P2Line     = 27
)

var w3P2Arms = [...]string{"ORACLE-SHADOW", "ORACLE-DIRECT"}

type w3P2Row []json.RawMessage

type w3P2NativeRows struct {
	Prewrite         []w3P2Row `json:"prewrite"`
	Publication      []w3P2Row `json:"publication"`
	PublicationTyped []w3P2Row `json:"publication_typed"`
}

func TestW3R53P2Product(t *testing.T) {
	stamp := w3P2Read(t, w3P2Native+".sha256")
	require.Equal(t, w3P2Transfer+"\n", string(stamp))
	transferBytes := w3P2Read(t, filepath.Join(w3P2Native, "transfer.json"))
	require.Equal(t, w3P2Transfer, w3P2Digest(transferBytes))
	var transfer struct {
		Schema string            `json:"schema"`
		Phase  string            `json:"phase"`
		Files  map[string]string `json:"files"`
	}
	require.NoError(t, json.Unmarshal(transferBytes, &transfer))
	require.Equal(t, "w3-bplus-ci-fixture-transfer/1", transfer.Schema)
	require.Equal(t, "native", transfer.Phase)
	require.Len(t, transfer.Files, 9)
	readNative := func(name string) []byte {
		t.Helper()
		member := "augment/" + name
		data := w3P2Read(t, filepath.Join(w3P2Native, member))
		require.Equal(t, transfer.Files[member], w3P2Digest(data), member)
		return data
	}

	manifest, err := filepath.Abs(filepath.Join(w3P2Fixture, "manifest.json"))
	require.NoError(t, err)
	manifestBytes := w3P2Read(t, manifest)
	require.Equal(t, w3P2Manifest, w3P2Digest(manifestBytes))
	require.Equal(t, manifestBytes, readNative("manifest.json"))
	var spec w3ProductManifest
	require.NoError(t, json.Unmarshal(manifestBytes, &spec))
	require.Equal(t, w3P2D26, spec.Commit)
	require.Equal(t, w3P2Corpus, spec.Corpus)
	require.Equal(t, "supported", spec.Scope)
	require.Len(t, spec.Files, 2)

	keys := [3]string{
		fmt.Sprintf(`%q`, w3P2Route),
		fmt.Sprintf(`[%q,"provides",%q,%q,%d]`, w3P2Owner, w3P2Route, w3P2Source, w3P2Line),
		fmt.Sprintf(`[%q,"handles_route",%q,%q,%d]`, w3P2Owner, w3P2Route, w3P2Source, w3P2Line),
	}
	var native [len(w3P2Arms)]w3P2NativeRows
	for i, arm := range w3P2Arms {
		readNative(arm + ".native-receipt.json")
		readNative(arm + ".binary.sha256")
		w3P2Accepted(t, spec.Files, readNative(arm+".accepted-inputs.ndjson"))
		require.NoError(t, json.Unmarshal(readNative(arm+".json"), &native[i]))
		for _, cut := range [][]w3P2Row{native[i].Prewrite, native[i].Publication, native[i].PublicationTyped} {
			require.Len(t, cut, len(keys), arm)
			for j, row := range cut {
				require.Len(t, row, 3, arm)
				require.Equal(t, [...]string{`"N"`, `"E"`, `"E"`}[j], string(row[0]), arm)
				require.Equal(t, keys[j], string(row[1]), arm)
			}
		}
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, path := range []string{"go.mod", w3P2Source} {
		data := w3P2Read(t, filepath.Join(w3P2Fixture, "src", path))
		require.Equal(t, spec.Files[path], w3P2Digest(data), path)
		dest := filepath.Join(root, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0700))
		require.NoError(t, os.WriteFile(dest, data, 0600))
	}
	out, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("W3_ROOT", root)
	t.Setenv("W3_OUT", out)
	t.Setenv("W3_MANIFEST", manifest)
	t.Setenv("W3_CORPUS", w3P2Corpus)
	t.Setenv("W3_SCOPE", "supported")
	t.Setenv("W3_PROFILE", "full")
	t.Setenv("W3_SPILL_BYTES", "1048576")
	for _, key := range []string{"W3_PRODUCT_CHILD", "W3_HISTORY_PARSE_DIR", "W3_ARRIVAL", "W3_PROFILE_QUERIES", "W3_R51_CL"} {
		t.Setenv(key, "")
	}
	w3ProductProjection(t, true)
	accepted := w3P2Read(t, filepath.Join(out, "accepted-inputs.ndjson"))
	acceptedFiles := w3P2Accepted(t, spec.Files, accepted)
	product := w3P2Published(t, out, keys, false)
	typed := w3P2Published(t, out, keys, true)

	wantCodes := []any{json.Number("200"), json.Number("400")}
	emptyCodes := []any{}
	wantProduct := []any{"[]int", wantCodes}
	wantReopened := []any{"[]string", emptyCodes}
	records := 0
	emit := func(kind string, v any) {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		records += len(kind) + 1 + len(b) + 1
		require.Less(t, records, 1<<20, "P2 observation transfer exceeds 1 MiB")
		fmt.Printf("%s %s\n", kind, b)
	}
	emit("R53_P2_PRODUCT_CAPTURE", map[string]any{
		"native_transfer_sha256": w3P2Transfer,
		"accepted_files":         acceptedFiles,
		"accepted_sha256":        w3P2Digest(accepted),
		"input":                  json.RawMessage(w3P2Read(t, filepath.Join(out, "product-input.ndjson"))),
		"complete":               json.RawMessage(w3P2Read(t, filepath.Join(out, "product-complete.ndjson"))),
	})
	for i, row := range product {
		container := "contract_owner_meta"
		if i == 0 {
			container = "contract_meta"
		}
		statusPath := "meta." + container + ".status_codes"
		logical := w3P2Value(t, row[2])
		status := w3P2Status(w3P2Value(t, typed[i][2]), container)
		arms := make(map[string]any, len(native))
		for j, arm := range w3P2Arms {
			var prewrite []json.RawMessage
			require.NoError(t, json.Unmarshal(native[j].Prewrite[i][2], &prewrite), arm)
			require.Len(t, prewrite, 2, arm)
			preStatus := w3P2Status(w3P2Value(t, prewrite[1]), container)
			reopened := native[j].Publication[i][2]
			reopenedStatus := w3P2Status(w3P2Value(t, native[j].PublicationTyped[i][2]), container)
			vsPrewrite := w3P2Diff("", logical, w3P2Value(t, prewrite[0]))
			vsReopened := w3P2Diff("", logical, w3P2Value(t, reopened))
			arms[arm] = map[string]any{
				"prewrite_logical": prewrite[0], "prewrite_status": preStatus, "vs_prewrite": vsPrewrite,
				"reopened_logical": reopened, "reopened_status": reopenedStatus, "vs_reopened": vsReopened,
			}
			// Non-fatal checks keep all three actual observations on mismatch.
			if !reflect.DeepEqual(wantProduct, preStatus) || !reflect.DeepEqual(wantReopened, reopenedStatus) {
				t.Errorf("R53_P2_NATIVE_STATUS %s %s: prewrite=%v reopened=%v", arm, row[1], preStatus, reopenedStatus)
			}
			wantDelta := []w3P2Delta{{statusPath, true, wantCodes, true, emptyCodes}}
			if len(vsPrewrite) != 0 || !reflect.DeepEqual(wantDelta, vsReopened) {
				t.Errorf("R53_P2_PRODUCT_ROW_MISMATCH %s %s: see R53_P2_PRODUCT_ROW", arm, row[1])
			}
		}
		if !reflect.DeepEqual(wantProduct, status) {
			t.Errorf("R53_P2_PRODUCT_STATUS %s: got %v; want %v", row[1], status, wantProduct)
		}
		emit("R53_P2_PRODUCT_ROW", map[string]any{
			"product": row, "product_status": status, "status_path": statusPath, "native": arms,
		})
	}
}

func w3P2Read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err, path)
	return data
}

func w3P2Digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func w3P2Accepted(t *testing.T, files map[string]string, data []byte) map[string]string {
	t.Helper()
	seen := make(map[string]string)
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var row []string
		err := dec.Decode(&row)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.Len(t, row, 3)
		require.Equal(t, "file", row[0])
		require.Contains(t, files, row[1])
		require.NotContains(t, seen, row[1])
		require.Equal(t, files[row[1]], row[2], row[1])
		seen[row[1]] = row[2]
	}
	require.Equal(t, files[w3P2Source], seen[w3P2Source], "route parser input must be accepted")
	return seen
}

// StageSearch's observer scans published Pebble rows and decodes their values.
// Read the logical and typed streams independently; do not infer Go types from JSON.
func w3P2Published(t *testing.T, dir string, keys [3]string, typed bool) [3]w3P2Row {
	t.Helper()
	stream, node, edge := "publication.ndjson", `"N"`, `"E"`
	if typed {
		stream, node, edge = "publication-families.ndjson.gz", `"typed-N-meta"`, `"typed-E-meta"`
	}
	f, err := os.Open(filepath.Join(dir, stream))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	var reader io.Reader = f
	if typed {
		z, err := gzip.NewReader(f)
		require.NoError(t, err)
		defer func() { require.NoError(t, z.Close()) }()
		reader = z
	}
	dec := json.NewDecoder(reader)
	var rows [3]w3P2Row
	for {
		var row w3P2Row
		err := dec.Decode(&row)
		if err == io.EOF {
			break
		}
		require.NoError(t, err, stream)
		require.Len(t, row, 3, stream)
		slot := 0
		switch string(row[0]) {
		case node:
			if string(row[1]) != keys[0] {
				continue
			}
		case edge:
			var key []json.RawMessage
			require.NoError(t, json.Unmarshal(row[1], &key), stream)
			require.Len(t, key, 5, stream)
			if string(key[2]) != keys[0] {
				continue
			}
			switch string(key[1]) {
			case `"provides"`:
				slot = 1
			case `"handles_route"`:
				slot = 2
			default:
				continue
			}
			require.Equal(t, keys[slot], string(row[1]), "unexpected route owner in %s: %s", stream, row)
		default:
			continue
		}
		require.Nil(t, rows[slot], "duplicate in %s: %s", stream, row)
		rows[slot] = row
	}
	for i, row := range rows {
		require.NotNil(t, row, "route row absent in %s: %s", stream, keys[i])
	}
	return rows
}

func w3P2Value(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber() // Keep exact integers, including confidence bits.
	var value any
	require.NoError(t, d.Decode(&value))
	return value
}

func w3P2Status(typed any, container string) any {
	field := func(v any, key string) any {
		parts, ok := v.([]any)
		if !ok || len(parts) != 3 || parts[0] != "map[string]interface {}" || parts[1] != false {
			return nil
		}
		fields, _ := parts[2].(map[string]any)
		return fields[key]
	}
	return field(field(typed, container), "status_codes")
}

type w3P2Delta struct {
	Field          string `json:"field"`
	ProductPresent bool   `json:"product_present"`
	Product        any    `json:"product"`
	NativePresent  bool   `json:"native_present"`
	Native         any    `json:"native"`
}

// Compare complete logical objects. Arrays are ordered field values. Report
// missing fields separately from nulls, without substituting a value on either side.
func w3P2Diff(path string, product, native any) []w3P2Delta {
	if reflect.DeepEqual(product, native) {
		return nil
	}
	p, pok := product.(map[string]any)
	n, nok := native.(map[string]any)
	if !pok || !nok {
		return []w3P2Delta{{path, true, product, true, native}}
	}
	keys := make(map[string]any, len(p)+len(n))
	maps.Copy(keys, p)
	maps.Copy(keys, n)
	var out []w3P2Delta
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		// Preserve field identity even if an unexpected key contains a dot.
		field := k
		if strings.ContainsAny(k, ".[]") {
			field = fmt.Sprintf("[%q]", k)
		}
		if path != "" {
			field = path + "." + field
		}
		pv, pp := p[k]
		nv, np := n[k]
		if !pp || !np {
			out = append(out, w3P2Delta{field, pp, pv, np, nv})
			continue
		}
		out = append(out, w3P2Diff(field, pv, nv)...)
	}
	return out
}
