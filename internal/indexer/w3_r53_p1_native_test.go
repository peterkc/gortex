package indexer

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	w3R53P1Fixture = "external-calls-p1"
	w3R53P1SHA = "e9ee8b0be53d57d6b3403661ab3d2c8fbbf7878330ad3ef7d1fd72abdbb5c1da"
	w3R53P1File = "internal/indexer/incremental_apply_laps.go"
	w3R53P1Raw = "native-raw-live"
	w3R53P1Pre = "pre-external-calls"
	w3R53P1Post = "post-external-calls"
	w3R53P1Dep = "dep::go.uber.org/zap::"
	w3R53P1Package = "external-call::dep::go.uber.org/zap"
)

type w3R53P1Capture struct {
	Cut  string               `json:"cut"`
	Rows [][3]json.RawMessage `json:"rows"`
}

func TestW3R53P1Native(t *testing.T) {
	archive := t.TempDir()
	dir := filepath.Join(archive, w3R53P1Fixture)
	require.NoError(t, os.Mkdir(dir, 0700))
	root, manifest := w3R53MiniFixture(t, w3R53P1Fixture)
	input, err := os.ReadFile(manifest)
	require.NoError(t, err)
	require.True(t, w3R53P1Manifest(input), "foreign fixture manifest")
	var spec w3NativeManifest
	require.NoError(t, json.Unmarshal(input, &spec))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), input, 0600))
	exe, err := os.Executable()
	require.NoError(t, err)
	exeSHA := w3NativeDigest(t, exe)
	for _, arm := range []struct{ name, route string }{
		{"ORACLE-SHADOW", "shadow"}, {"ORACLE-DIRECT", "direct"},
	} {
		t.Run(arm.name, func(t *testing.T) {
			out := t.TempDir()
			t.Setenv("W3_ROOT", root)
			t.Setenv("W3_OUT", out)
			t.Setenv("W3_MANIFEST", manifest)
			t.Setenv("W3_CORPUS", w3R53MiniCorpus)
			t.Setenv("W3_SCOPE", "supported")
			t.Setenv("W3_PROFILE", "full")
			t.Setenv("W3_BPLUS_SMALL_FIXTURE", "r53-external-p1")
			t.Setenv("W3_NATIVE_PATH", arm.route)
			for _, key := range []string{"W3_BPLUS_FLOOR", "W3_NATIVE_K3", "W3_R51_CL", "W3_R51_LINEAGE_LIMITS", "W3_BPLUS_WRITER_SITES", "W3_PROFILE_FORMAT_CONTROL", "W3_PROFILE_QUERIES", "GORTEX_SYNTH_EXTERNAL_CALLS"} {
				t.Setenv(key, "")
			}
			w3NativeLanguageProjection(t, true)
			accepted, err := os.ReadFile(filepath.Join(out, "accepted-inputs.ndjson"))
			require.NoError(t, err)
			w3R53MiniCheckAccepted(t, accepted, spec.Files)
			var actual struct {
				ManifestSHA          string   `json:"manifest_sha256"`
				RequestedPath        string   `json:"requested_path"`
				Shadow               *bool    `json:"shadow"`
				DrainedEdges         *int     `json:"drained_edges"`
				Cuts                 []string `json:"p1_cuts"`
				ExternalCalls        int      `json:"p1_external_calls"`
				ExternalCallsEnabled *bool    `json:"p1_external_calls_enabled"`
				ExternalCallsEnv     *string  `json:"p1_external_calls_env"`
				Streams              map[string]struct {
					Rows int    `json:"rows"`
					SHA  string `json:"sha256"`
				} `json:"streams"`
			}
			receipt := w3R53MiniReadJSON(t, filepath.Join(out, "native-receipt.json"), &actual)
			require.Equal(t, w3R53P1SHA, actual.ManifestSHA)
			require.Equal(t, arm.route, actual.RequestedPath)
			require.NotNil(t, actual.Shadow)
			require.NotNil(t, actual.DrainedEdges)
			require.Equal(t, arm.route == "shadow", *actual.Shadow)
			if *actual.Shadow {
				require.Positive(t, *actual.DrainedEdges)
			} else {
				require.Zero(t, *actual.DrainedEdges)
			}
			require.Equal(t, []string{w3R53P1Raw, "after-main", "pre-framework-1", "post-frameworks", w3R53P1Pre, w3R53P1Post, "publication"}, actual.Cuts)
			require.GreaterOrEqual(t, actual.ExternalCalls, 4)
			require.NotNil(t, actual.ExternalCallsEnabled)
			require.True(t, *actual.ExternalCallsEnabled)
			require.NotNil(t, actual.ExternalCallsEnv)
			require.Empty(t, *actual.ExternalCallsEnv)

			captures := []w3R53P1Capture{}
			observed := make(map[string]map[w3R53P1Key]map[string]any)
			for _, cut := range []string{w3R53P1Raw, w3R53P1Pre, w3R53P1Post} {
				capture, rows := w3R53P1Read(t, out, cut)
				captures = append(captures, capture)
				observed[cut] = rows
			}
			b, err := json.Marshal(captures)
			require.NoError(t, err)
			// A failed reproduction still shows the actual rows in the group log.
			t.Logf("R53_P1_ACTUAL %s %s", arm.route, b)
			require.NoError(t, w3R53P1Check(observed, *actual.Shadow))
			for suffix, data := range map[string][]byte{
				".json": append(b, '\n'),
				".native-receipt.json": receipt,
				".accepted-inputs.ndjson": accepted,
				".binary.sha256": []byte(exeSHA+"  "+exe+"\n"),
			} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+suffix), data, 0600))
			}
			for _, cut := range []string{w3R53P1Raw, w3R53P1Pre, w3R53P1Post} {
				stream, ok := actual.Streams[cut]
				require.True(t, ok, "%s/%s: missing recorder receipt", arm.route, cut)
				w3R53P1Export(t, out, arm.route, cut, stream.Rows, stream.SHA)
			}
		})
	}
	if !t.Failed() {
		w3BPlusSmallArchive(t, archive)
	}
}

// Export the recorder's exact bytes, without a second walk or JSON re-encoding.
// Keep this separate from the legacy selected archive and its 1 MiB cap.
const (
	w3R53P1MaxRaw  = 64 << 20
	w3R53P1MaxGzip = 4 << 20
	w3R53P1MaxRows = 100_000
	w3R53P1Chunk   = 3000 // compressed bytes; exactly 4000 base64 characters
)

type w3R53P1GzipBuffer struct{ bytes.Buffer }

func (b *w3R53P1GzipBuffer) Write(p []byte) (int, error) {
	if len(p) > w3R53P1MaxGzip-b.Len() {
		return 0, fmt.Errorf("P1 full stream exceeds %d gzip bytes", w3R53P1MaxGzip)
	}
	return b.Buffer.Write(p)
}

func w3R53P1Export(t *testing.T, out, scope, cut string, wantRows int, wantSHA string) {
	t.Helper()
	id := scope + "/" + cut
	require.Positive(t, wantRows, "%s: missing or empty recorder stream", id)
	require.LessOrEqual(t, wantRows, w3R53P1MaxRows, "%s: row limit", id)
	f, err := os.Open(filepath.Join(out, cut+".ndjson"))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()

	var compressed w3R53P1GzipBuffer
	z := gzip.NewWriter(&compressed)
	digest := sha256.New()
	w := io.MultiWriter(digest, z)
	r := io.LimitReader(f, w3R53P1MaxRaw+1)
	var buf [32 << 10]byte
	var last byte
	rawBytes, rows := 0, 0
	for {
		n, err := r.Read(buf[:])
		if n > 0 {
			rawBytes += n
			require.LessOrEqual(t, rawBytes, w3R53P1MaxRaw, "%s: raw byte limit", id)
			part := buf[:n]
			rows += bytes.Count(part, []byte{'\n'})
			require.LessOrEqual(t, rows, wantRows, "%s: too many rows", id)
			last = part[n-1]
			_, writeErr := w.Write(part)
			require.NoError(t, writeErr, "%s: compress full stream", id)
		}
		if err == io.EOF {
			break
		}
		require.NoError(t, err, "%s: read full stream", id)
	}
	require.NoError(t, z.Close(), "%s: close gzip member", id)
	require.Equal(t, byte('\n'), last, "%s: unterminated last row", id)
	require.Equal(t, wantRows, rows, "%s: recorder row count", id)
	gotSHA := fmt.Sprintf("%x", digest.Sum(nil))
	require.Equal(t, wantSHA, gotSHA, "%s: recorder digest", id)

	whole := compressed.Bytes()
	chunks := (len(whole) + w3R53P1Chunk - 1) / w3R53P1Chunk
	_, err = fmt.Printf("R53_P1_FULL_STREAM scope=%s cut=%s bytes=%d rows=%d sha256=%s gzip_bytes=%d chunks=%d\n",
		scope, cut, rawBytes, rows, gotSHA, len(whole), chunks)
	require.NoError(t, err, "%s: write stream manifest", id)
	for i := 0; i < chunks; i++ {
		part := whole[i*w3R53P1Chunk : min((i+1)*w3R53P1Chunk, len(whole))]
		_, err := fmt.Printf("R53_P1_FULL_CHUNK %s %s %d %s\n", scope, cut, i, base64.StdEncoding.EncodeToString(part))
		require.NoError(t, err, "%s: write stream chunk %d", id, i)
	}
}

type w3R53P1Key struct {
	line int
	to   string
}

func w3R53P1Read(t *testing.T, out, cut string) (w3R53P1Capture, map[w3R53P1Key]map[string]any) {
	t.Helper()
	f, err := os.Open(filepath.Join(out, cut+".ndjson"))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	capture := w3R53P1Capture{Cut: cut, Rows: [][3]json.RawMessage{}}
	rows := make(map[w3R53P1Key]map[string]any)
	dec := json.NewDecoder(f)
	for {
		var row []json.RawMessage
		err := dec.Decode(&row)
		if err == io.EOF {
			slices.SortFunc(capture.Rows, func(a, b [3]json.RawMessage) int {
				return bytes.Compare(a[1], b[1])
			})
			return capture, rows
		}
		require.NoError(t, err)
		require.Len(t, row, 3)
		if string(row[0]) != `"E"` {
			continue
		}
		var key []json.RawMessage
		require.NoError(t, json.Unmarshal(row[1], &key))
		require.Len(t, key, 5)
		if string(key[1]) != `"calls"` || string(key[3]) != `"`+w3R53P1File+`"` {
			continue
		}
		var slot w3R53P1Key
		require.NoError(t, json.Unmarshal(key[4], &slot.line))
		require.NoError(t, json.Unmarshal(key[2], &slot.to))
		if !w3R53P1Select(cut, slot) {
			continue
		}
		require.Equal(t, `"`+w3R53P1Caller(slot.line)+`"`, string(key[0]), "%s %+v caller", cut, slot)
		payload := json.NewDecoder(bytes.NewReader(row[2]))
		payload.UseNumber()
		var value map[string]any
		require.NoError(t, payload.Decode(&value))
		require.Contains(t, value, "meta")
		require.IsType(t, json.Number(""), value["confidence_bits"])
		require.Equal(t, w3R53P1Caller(slot.line), value["from"])
		require.Equal(t, "calls", value["kind"])
		require.Equal(t, slot.to, value["to"])
		require.Equal(t, w3R53P1File, value["file_path"])
		require.Equal(t, json.Number(fmt.Sprint(slot.line)), value["line"])
		require.NotContains(t, rows, slot, "%s duplicate full key", cut)
		rows[slot] = value
		capture.Rows = append(capture.Rows, [3]json.RawMessage{row[0], row[1], row[2]})
	}
}

func w3R53P1Caller(line int) string {
	switch line {
	case 21:
		return w3R53P1File + "::Indexer.startApplyLaps"
	case 32, 33:
		return w3R53P1File + "::Indexer.applyLap"
	default:
		return w3R53P1File + "::Indexer.finishApplyLaps"
	}
}

func w3R53P1Check(observed map[string]map[w3R53P1Key]map[string]any, shadow bool) error {
	args := []any{"prior_in_edges", "inEdges"}
	if shadow {
		args = []any{"prior_out_edges", "outEdges"}
	}
	meta := map[string]any{"arg_names": args, "callee": "Int", "return_usage": "argument"}
	raw := w3R53P1Key{45, "unresolved::extern::go.uber.org/zap::Int"}
	if err := w3R53P1Equal(w3R53P1Raw, observed[w3R53P1Raw], map[w3R53P1Key]map[string]any{
		raw: w3R53P1Value(raw, meta),
	}); err != nil {
		return err
	}
	pre, post := observed[w3R53P1Pre], observed[w3R53P1Post]
	wantPre, wantPost := w3R53P1Expected(args, pre)
	if err := w3R53P1Equal(w3R53P1Pre, pre, wantPre); err != nil {
		return err
	}
	return w3R53P1Equal(w3R53P1Post, post, wantPost)
}

func w3R53P1Expected(repeatedArgs []any, pre map[w3R53P1Key]map[string]any) (map[w3R53P1Key]map[string]any, map[w3R53P1Key]map[string]any) {
	wantPre := make(map[w3R53P1Key]map[string]any)
	wantPost := make(map[w3R53P1Key]map[string]any)
	control := w3R53P1Key{21, "stdlib::time::Now"}
	wantPre[control], wantPost[control] = pre[control], pre[control]
	for _, tc := range []struct {
		line   int
		symbol string
		args   []any
	}{
		{32, "Float64", nil},
		{33, "Int64", nil},
		{44, "Int", []any{"staged_files", "staged"}},
		{44, "String", []any{"repo", "repoPrefix"}},
		{45, "Int", repeatedArgs},
	} {
		old := w3R53P1Key{tc.line, w3R53P1Dep + tc.symbol}
		meta := map[string]any{"return_usage": "argument"}
		if tc.args != nil {
			meta["arg_names"], meta["callee"] = tc.args, tc.symbol
		}
		wantPre[old] = w3R53P1Value(old, meta)
		if tc.symbol == "String" {
			continue // Same line/package as Int; the smaller symbol key wins.
		}
		meta = map[string]any{"return_usage": "argument", "external_call": true, "go_extern_target": old.to}
		if tc.args != nil {
			meta["arg_names"], meta["callee"] = tc.args, tc.symbol
		}
		key := w3R53P1Key{tc.line, w3R53P1Package}
		value := w3R53P1Value(key, meta)
		value["confidence_bits"], value["confidence_label"], value["origin"] = json.Number("4602678819172646912"), "INFERRED", "text_matched"
		wantPost[key] = value
	}
	return wantPre, wantPost
}

func w3R53P1Value(key w3R53P1Key, meta map[string]any) map[string]any {
	return map[string]any{
		"confidence_bits": json.Number("0"), "meta": meta,
		"file_path": w3R53P1File, "kind": "calls", "line": json.Number(fmt.Sprint(key.line)),
		"from": w3R53P1Caller(key.line), "to": key.to,
	}
}

func w3R53P1Equal(cut string, got, want map[w3R53P1Key]map[string]any) error {
	if len(got) != len(want) {
		return fmt.Errorf("%s: got %d selected keys, want %d", cut, len(got), len(want))
	}
	for key, value := range want {
		if got[key] == nil || !reflect.DeepEqual(got[key], value) {
			return fmt.Errorf("%s: missing or different full row %+v: got %v, want %v", cut, key, got[key], value)
		}
	}
	return nil
}

func w3R53P1Select(cut string, key w3R53P1Key) bool {
	if cut == w3R53P1Raw {
		return key.line == 45 && (strings.Contains(key.to, "go.uber.org/zap") || strings.HasPrefix(key.to, "external-call::"))
	}
	switch key.line {
	case 21:
		return strings.Contains(key.to, "::time") || strings.HasPrefix(key.to, "external-call::")
	case 32, 33, 44, 45:
		return strings.Contains(key.to, "go.uber.org/zap") || strings.HasPrefix(key.to, "external-call::")
	}
	return false
}

func w3R53P1Manifest(input []byte) bool {
	return fmt.Sprintf("%x", sha256.Sum256(input)) == w3R53P1SHA
}

func TestW3R53P1RejectsInvalidEvidence(t *testing.T) {
	manifest, err := os.ReadFile(filepath.Join(w3R53MiniDir, w3R53P1Fixture, "manifest.json"))
	require.NoError(t, err)
	require.True(t, w3R53P1Manifest(manifest))
	require.False(t, w3R53P1Manifest(append(manifest, ' ')))
	require.True(t, w3BPlusProjectionMode(w3R53MiniCorpus, "supported", "r53-external-p1", true))
	require.False(t, w3BPlusProjectionMode(w3R53MiniCorpus, "supported", "r53-external-p1", false))
	require.False(t, w3BPlusProjectionMode(w3R53MiniCorpus, "mixed", "r53-external-p1", true))

	args := []any{"prior_in_edges", "inEdges"}
	raw := w3R53P1Key{45, "unresolved::extern::go.uber.org/zap::Int"}
	control := w3R53P1Key{21, "stdlib::time::Now"}
	pre, post := w3R53P1Expected(args, map[w3R53P1Key]map[string]any{
		control: w3R53P1Value(control, nil),
	})
	observed := map[string]map[w3R53P1Key]map[string]any{
		w3R53P1Raw: {raw: w3R53P1Value(raw, map[string]any{"arg_names": args, "callee": "Int", "return_usage": "argument"})},
		w3R53P1Pre: pre,
		w3R53P1Post: post,
	}
	require.NoError(t, w3R53P1Check(observed, false)) // Check the rejection-test setup only.
	require.ErrorContains(t, w3R53P1Check(observed, true), w3R53P1Raw)
	observed[w3R53P1Post] = pre
	require.ErrorContains(t, w3R53P1Check(observed, false), w3R53P1Post)
	observed[w3R53P1Post] = post
	delete(pre, control)
	require.ErrorContains(t, w3R53P1Check(observed, false), w3R53P1Pre)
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
