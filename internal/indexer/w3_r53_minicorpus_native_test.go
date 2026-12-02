package indexer

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Reuse the completed native observer, not the selected-only K3 arm, and
// archive only selected logical rows and their actual route/input receipts.
func TestW3R53MiniNative(t *testing.T) {
	archive := t.TempDir()
	limits := filepath.Join(t.TempDir(), "r51-limits.json")
	require.NoError(t, os.WriteFile(limits, []byte(`{"Rows":100000,"Bytes":33554432,"RowBytes":4194304}`), 0600))
	exe, err := os.Executable()
	require.NoError(t, err)
	exeSHA := w3NativeDigest(t, exe)
	for _, fixture := range w3R53MiniFixtureNames(t) {
		t.Run(fixture, func(t *testing.T) {
			dir := filepath.Join(archive, fixture)
			require.NoError(t, os.Mkdir(dir, 0700))
			root, manifest := w3R53MiniFixture(t, fixture)
			input, err := os.ReadFile(manifest)
			require.NoError(t, err)
			manifestSHA := w3NativeDigest(t, manifest)
			var spec w3NativeManifest
			require.NoError(t, json.Unmarshal(input, &spec))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), input, 0600))
			var sites []w3R53MiniSite
			siteBytes := w3R53MiniReadJSON(t, filepath.Join(filepath.Dir(manifest), "sites.json"), &sites)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "sites.json"), siteBytes, 0600))
			for _, arm := range []struct{ name, route string }{{"ORACLE", "auto"}, {"ORACLE-SHADOW", "shadow"}, {"ORACLE-DIRECT", "direct"}} {
				t.Run(arm.name, func(t *testing.T) {
					out := t.TempDir()
					t.Setenv("W3_ROOT", root)
					t.Setenv("W3_OUT", out)
					t.Setenv("W3_MANIFEST", manifest)
					t.Setenv("W3_CORPUS", w3R53MiniCorpus)
					t.Setenv("W3_SCOPE", "supported")
					t.Setenv("W3_PROFILE", "full")
					t.Setenv("W3_BPLUS_SMALL_FIXTURE", "r53-minicorpus")
					t.Setenv("W3_NATIVE_PATH", arm.route)
					for _, key := range []string{"W3_BPLUS_FLOOR", "W3_NATIVE_K3", "W3_R51_CL", "W3_BPLUS_WRITER_SITES", "W3_PROFILE_FORMAT_CONTROL", "W3_PROFILE_QUERIES"} {
						t.Setenv(key, "")
					}
					t.Setenv("W3_R51_LINEAGE_LIMITS", limits)
					w3NativeLanguageProjection(t, true)
					accepted, err := os.ReadFile(filepath.Join(out, "accepted-inputs.ndjson"))
					require.NoError(t, err)
					w3R53MiniCheckAccepted(t, accepted, spec.Files)
					receipt, err := os.ReadFile(filepath.Join(out, "native-receipt.json"))
					require.NoError(t, err)
					var actual struct {
						ManifestSHA   string `json:"manifest_sha256"`
						RequestedPath string `json:"requested_path"`
						Shadow        *bool  `json:"shadow"`
						DrainedEdges  *int   `json:"drained_edges"`
					}
					require.NoError(t, json.Unmarshal(receipt, &actual))
					require.Equal(t, manifestSHA, actual.ManifestSHA)
					require.Equal(t, arm.route, actual.RequestedPath)
					require.NotNil(t, actual.Shadow)
					require.NotNil(t, actual.DrainedEdges)
					if arm.route != "auto" {
						require.Equal(t, arm.route == "shadow", *actual.Shadow)
					}
					if *actual.Shadow {
						require.Positive(t, *actual.DrainedEdges)
					} else {
						require.Zero(t, *actual.DrainedEdges)
					}
					refs := filepath.Join(dir, arm.name+".refs.ndjson")
					w3R53MiniRefs(t, out, refs, sites)
					w3R53MiniCheckWriterRefs(t, refs, *actual.Shadow)
					rows := w3R53MiniProject(t, fixture, map[string]string{
						"raw-admission": filepath.Join(out, "native-raw-live.ndjson"),
						"after-main":    filepath.Join(out, "after-main.ndjson"),
						"publication":   filepath.Join(out, "publication.ndjson"),
					})
					require.NotEmpty(t, rows)
					b, err := json.Marshal(rows)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".json"), append(b, '\n'), 0600))
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".native-receipt.json"), receipt, 0600))
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".accepted-inputs.ndjson"), accepted, 0600))
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".binary.sha256"), []byte(exeSHA+"  "+exe+"\n"), 0600))
				})
			}
		})
	}
	if !t.Failed() {
		w3BPlusSmallArchive(t, archive)
	}
}

// Check the writer fields in the refs this capture will archive.
func w3R53MiniCheckWriterRefs(t *testing.T, refs string, shadow bool) {
	t.Helper()
	f, err := os.Open(refs)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	dec := json.NewDecoder(f)
	drainBatches := map[string]bool{}
	var sawShadowRow, sawCommit, sawDrainCommit bool
	for {
		var ref [3]json.RawMessage
		err := dec.Decode(&ref)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if string(ref[0]) != `"r51-native-lineage"` {
			continue
		}
		var event struct {
			Producer string                     `json:"producer"`
			Op       string                     `json:"op"`
			Data     map[string]json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(ref[2], &event))
		line := string(ref[1])
		batch := string(event.Data["batch"])
		switch {
		case event.Producer == "shadow.add-batch" && event.Op == "row":
			switch string(event.Data["outcome"]) {
			case `"inserted"`, `"replaced"`:
				for _, key := range []string{"shard", "slot"} {
					var index *int
					require.NoError(t, json.Unmarshal(event.Data[key], &index), "shadow.add-batch %s at lineage line %s", key, line)
					require.NotNil(t, index, "shadow.add-batch %s at lineage line %s", key, line)
					require.GreaterOrEqual(t, *index, 0, "shadow.add-batch %s at lineage line %s", key, line)
				}
				sawShadowRow = true
			}
		case event.Producer == "shadow.drain" && event.Op == "batch":
			require.NotEmpty(t, batch, "shadow.drain batch at lineage line %s", line)
			drainBatches[batch] = true
		case event.Producer == "sqlite.add-batch" && event.Op == "write-committed":
			drain := drainBatches[batch]
			require.Equal(t, fmt.Sprint(drain), string(event.Data["drain"]), "sqlite.add-batch write-committed drain at lineage line %s", line)
			sawCommit = true
			sawDrainCommit = sawDrainCommit || drain
		}
	}
	require.Equal(t, shadow, sawShadowRow, "successful shadow.add-batch row in refs")
	require.True(t, sawCommit, "sqlite.add-batch write-committed in refs")
	require.Equal(t, shadow, sawDrainCommit, "sqlite.add-batch commit for a shadow drain batch in refs")
}

// Every selected source must enter the real parser input observer. go.mod
// may be consumed separately as module support rather than a parser source.
func w3R53MiniCheckAccepted(t *testing.T, accepted []byte, files map[string]string) {
	t.Helper()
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
		require.Contains(t, files, row[1])
		require.Equal(t, files[row[1]], row[2])
		require.NotContains(t, seen, row[1])
		seen[row[1]] = row[2]
	}
	for path, digest := range files {
		if path != "go.mod" {
			require.Equal(t, digest, seen[path], "missing accepted source or digest mismatch: %s", path)
		}
	}
}

// Keep the bytes from the producer, including integer confidence bits and object
// field order. Line numbers refer to the original sealed file, not this slice.
func w3R53MiniRefs(t *testing.T, out, dest string, sites []w3R53MiniSite) {
	t.Helper()
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	write := func(stream string, n int, raw []byte) {
		_, err := fmt.Fprintf(f, "[%q,%d,%s]\n", stream, n, raw)
		require.NoError(t, err)
	}
	scan := func(stream string, visit func(int, []byte)) {
		in, err := os.Open(filepath.Join(out, stream+".ndjson"))
		require.NoError(t, err)
		defer func() { require.NoError(t, in.Close()) }()
		s := bufio.NewScanner(in)
		s.Buffer(make([]byte, 65536), 16<<20)
		for n := 1; s.Scan(); n++ {
			visit(n, s.Bytes())
		}
		require.NoError(t, s.Err(), "%s", stream)
	}
	decode := func(raw []byte) any {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		require.NoError(t, d.Decode(&v))
		return v
	}
	for _, stream := range []string{"raw-admission", "native-raw-row-receipts", "native-raw-live", "after-main", "publication", "native-events"} {
		scan(stream, func(n int, raw []byte) {
			var row []json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &row))
			require.Len(t, row, 3)
			if stream == "native-events" {
				switch string(row[0]) {
				case `"path-selected"`, `"graph-cut"`, `"shadow-drain-edge-batch"`:
					write(stream, n, raw)
				}
			} else if string(row[0]) == `"E"` && w3R53MiniTouches(decode(row[1]), sites) {
				write(stream, n, raw)
			}
		})
	}

	// The site-filtered recorder observes whole batches. Copy the selected rows
	// plus their original window markers, not all unrelated rows in a batch.
	const stream = "r51-native-lineage"
	keep := map[int]bool{}
	selected := map[json.Number]bool{}
	anchors := map[int]json.Number{}
	scan(stream, func(n int, raw []byte) {
		v := decode(raw).(map[string]any)
		switch v["type"] {
		case "header", "footer":
			keep[n] = true
		case "event":
			require.Equal(t, json.Number(fmt.Sprint(n-1)), v["seq"])
			data := v["data"].(map[string]any)
			window, _ := data["window"].(json.Number)
			if v["producer"] == "shadow.drain" {
				window, _ = data["batch"].(json.Number)
			}
			if v["producer"] == "packet.cut" || w3R53MiniTouches(data, sites) {
				keep[n] = true
				if window != "" && window != "0" {
					selected[window] = true
				}
			}
			switch v["op"] {
			case "statement", "complete", "write-committed", "closed", "batch", "no-write":
				anchors[n] = window
			}
		default:
			t.Fatalf("unexpected lineage row type at %d: %v", n, v["type"])
		}
	})
	scan(stream, func(n int, raw []byte) {
		if keep[n] || selected[anchors[n]] {
			write(stream, n, raw)
		}
	})
}

// Writer shapes include both logical edges and physical pre/postimage keys.
// Select by the fixture's path, kind and line, never by a predicted payload.
func w3R53MiniTouches(v any, sites []w3R53MiniSite) bool {
	var kind, file, line any
	switch x := v.(type) {
	case map[string]any:
		kind, file, line = x["kind"], x["file_path"], x["line"]
		for _, child := range x {
			if w3R53MiniTouches(child, sites) {
				return true
			}
		}
	case []any:
		if len(x) == 5 {
			kind, file, line = x[1], x[3], x[4]
		}
		for _, child := range x {
			if w3R53MiniTouches(child, sites) {
				return true
			}
		}
	default:
		return false
	}
	for _, site := range sites {
		if kind == site.Kind && file == site.Path && line == json.Number(fmt.Sprint(site.Line)) {
			return true
		}
	}
	return false
}

func TestW3R53MiniRefs(t *testing.T) {
	dir := t.TempDir()
	put := func(stream, rows string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, stream+".ndjson"), []byte(rows+"\n"), 0600))
	}
	const other = `["E",["from","calls","to","p.go",10],{}]`
	const selected = `["E",["from","calls","to","p.go",9],{"confidence_bits":18446744073709551615}]`
	for _, stream := range []string{"raw-admission", "native-raw-row-receipts", "native-raw-live", "after-main", "publication"} {
		put(stream, other+"\n"+selected+"\n"+selected)
	}
	put("native-events", `["path-selected","cold",{"shadow":true}]`)
	const header = `{"type":"header"}`
	const footer = `{"type":"footer"}`
	const stmt = `{"type":"event","seq":1,"producer":"sqlite.add-batch","op":"statement","data":{"window":7}}`
	const hit = `{"type":"event","seq":2,"producer":"sqlite.add-batch","op":"statement-row","data":{"window":7,"after":{"value":{"key":["from","calls","to","p.go",9]}}}}`
	const miss = `{"type":"event","seq":3,"producer":"sqlite.add-batch","op":"statement-row","data":{"window":7,"logical_offer":{"kind":"reads","file_path":"p.go","line":9}}}`
	const closeHit = `{"type":"event","seq":4,"producer":"sqlite.add-batch","op":"write-committed","data":{"window":7}}`
	const closeMiss = `{"type":"event","seq":5,"producer":"sqlite.add-batch","op":"write-committed","data":{"window":8}}`
	put("r51-native-lineage", strings.Join([]string{header, stmt, hit, miss, closeHit, closeMiss, footer}, "\n"))
	file := filepath.Join(dir, "refs.ndjson")
	w3R53MiniRefs(t, dir, file, []w3R53MiniSite{{Path: "p.go", Line: 9, Kind: "calls"}})
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	var want []string
	for _, stream := range []string{"raw-admission", "native-raw-row-receipts", "native-raw-live", "after-main", "publication"} {
		for _, line := range []int{2, 3} {
			want = append(want, fmt.Sprintf("[%q,%d,%s]", stream, line, selected))
		}
	}
	want = append(want, `["native-events",1,["path-selected","cold",{"shadow":true}]]`)
	for _, row := range []struct {
		line int
		raw  string
	}{{1, header}, {2, stmt}, {3, hit}, {5, closeHit}, {7, footer}} {
		want = append(want, fmt.Sprintf(`["r51-native-lineage",%d,%s]`, row.line, row.raw))
	}
	require.Equal(t, strings.Join(want, "\n")+"\n", string(b))
}
