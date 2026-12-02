// Disposable R53 P1 diagnostic, not D26 acceptance.
package indexer

import (
	"bytes"
	"crypto/sha256"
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
	w3R53P1File = "internal/indexer/incremental_apply_laps.go"
	w3R53P1NativeDir = "testdata/w3-r53-minicorpus-native"
	w3R53P1ManifestSHA = "e9ee8b0be53d57d6b3403661ab3d2c8fbbf7878330ad3ef7d1fd72abdbb5c1da"
	w3R53P1TransferSHA = "b26cf136763e8a7bea21509cb7426db53c5e399ba71577eb2c610fdc77b2a1dc"
	w3R53P1Raw = "native-raw-live"
	w3R53P1Pre = "pre-external-calls"
	w3R53P1Post = "post-external-calls"
)

type w3R53P1Cut struct {
	Cut string `json:"cut"`
	Rows [][]json.RawMessage `json:"rows"`
}

type w3R53P1CutEvent struct {
	Cut string `json:"cut"`
	Enabled *bool `json:"enabled"`
	Moves *uint64 `json:"moves"`
}

type w3R53P1Key struct {
	From, Kind, To, File string
	Line int
}

type w3R53P1Rows map[int][]json.RawMessage

func TestW3R53P1Product(t *testing.T) {
	root, manifest := w3R53MiniFixture(t, w3R53P1Fixture)
	fixtureBytes, err := os.ReadFile(manifest)
	require.NoError(t, err)
	require.Equal(t, w3R53P1ManifestSHA, fmt.Sprintf("%x", sha256.Sum256(fixtureBytes)))
	var spec w3ProductManifest
	require.NoError(t, json.Unmarshal(fixtureBytes, &spec))
	require.Len(t, spec.Files, 3)
	require.Contains(t, spec.Files, "go.mod")
	require.Contains(t, spec.Files, w3R53P1File)
	require.Contains(t, spec.Files, "internal/indexer/indexer.go")
	shadow, direct := w3R53P1Native(t, fixtureBytes, spec.Files)

	out, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("W3_ROOT", root)
	t.Setenv("W3_OUT", out)
	t.Setenv("W3_MANIFEST", manifest)
	t.Setenv("W3_CORPUS", w3R53MiniCorpus)
	t.Setenv("W3_SCOPE", "supported")
	t.Setenv("W3_PROFILE", "full")
	t.Setenv("W3_SPILL_BYTES", "1048576")
	t.Setenv("W3_PRODUCT_CHILD", "")
	t.Setenv("W3_R53_P1", "1")
	for _, key := range []string{"W3_HISTORY_PARSE_DIR", "W3_ARRIVAL", "W3_PROFILE_QUERIES", "W3_R51_CL", "GORTEX_SYNTH_EXTERNAL_CALLS"} {
		t.Setenv(key, "")
	}
	w3ProductProjection(t, true)
	accepted, err := os.ReadFile(filepath.Join(out, "accepted-inputs.ndjson"))
	require.NoError(t, err)
	w3R53P1Accepted(t, accepted, spec.Files)
	var events []w3R53P1CutEvent
	digest, count := w3R53P1Stream(t, filepath.Join(out, "r53-p1-cuts.ndjson"), func(dec *json.Decoder) error {
		var event w3R53P1CutEvent
		if err := dec.Decode(&event); err != nil {
			return err
		}
		events = append(events, event)
		return nil
	})
	require.Equal(t, 3, count)
	require.Equal(t, w3R53P1CutEvent{Cut: "raw-admission"}, events[0])
	require.Equal(t, w3R53P1Pre, events[1].Cut)
	require.NotNil(t, events[1].Enabled)
	require.True(t, *events[1].Enabled, "external synthesis must be enabled")
	require.Nil(t, events[1].Moves)
	require.Equal(t, w3R53P1Post, events[2].Cut)
	require.Nil(t, events[2].Enabled)
	require.NotNil(t, events[2].Moves, "missing actual pass count")
	t.Logf("R53_P1_PRODUCT_CUTS sha256=%s events=%s", digest, w3R53P1JSON(t, events))

	product := make(map[string]w3R53P1Rows)
	var fullCuts []w3R53P1FullCut
	for _, pair := range []struct{ aligned, actual string }{
		{w3R53P1Raw, "raw-admission"}, {w3R53P1Pre, w3R53P1Pre}, {w3R53P1Post, w3R53P1Post},
	} {
		// The raw arm is the surviving live projection, not parse offers.
		rows := make(w3R53P1Rows)
		seen := make(map[w3R53P1Key]bool)
		digest, count := w3R53P1Stream(t, filepath.Join(out, pair.actual+".ndjson"), func(dec *json.Decoder) error {
			var row []json.RawMessage
			if err := dec.Decode(&row); err != nil {
				return err
			}
			w3R53P1Collect(t, pair.aligned, row, rows, seen)
			return nil
		})
		require.Positive(t, count, "empty Product capture stream: %s", pair.actual)
		w3R53P1Sort(rows)
		product[pair.aligned] = rows
		t.Logf("R53_P1_PRODUCT_STREAM cut=%s rows=%d sha256=%s", pair.actual, count, digest)
		fullCuts = append(fullCuts, w3R53P1FullCut{cut: pair.actual, rows: count, sha: digest})
	}

	// Print the complete eleven aligned controls before any diagnostic failure.
	// Line 45 retains an independent raw winner from one native arm; never
	// average the arms or infer its winner from the post-synthesis row.
	rawWinner := w3R53P1Outcome(product[w3R53P1Raw][45], shadow[w3R53P1Raw][45], direct[w3R53P1Raw][45])
	for _, cut := range []string{w3R53P1Raw, w3R53P1Pre, w3R53P1Post} {
		for _, line := range w3R53P1Lines(cut) {
			p, s, d := product[cut][line], shadow[cut][line], direct[cut][line]
			keysOK := w3R53P1KeysOK(t, cut, line, p)
			status := w3R53P1Outcome(p, s, d)
			if !keysOK {
				status = "wrong-key-set"
				if len(p) == 0 {
					status = "no-rows"
				}
			}
			t.Logf("R53_P1_PRODUCT %s", w3R53P1JSON(t, map[string]any{
				"cut": cut, "product_cut": map[string]string{w3R53P1Raw: "raw-admission", w3R53P1Pre: w3R53P1Pre, w3R53P1Post: w3R53P1Post}[cut],
				"line": line, "outcome": status, "required_keys": keysOK,
				"matches_shadow": reflect.DeepEqual(p, s), "matches_direct": reflect.DeepEqual(p, d),
				"product": w3R53P1NonNil(p), "native_shadow": s, "native_direct": d,
				"line45_raw_winner": rawWinner, "manifest_sha256": w3R53P1ManifestSHA, "transfer_sha256": w3R53P1TransferSHA,
			}))
			if !keysOK || (line != 45 && status != "matches-both") || (line == 45 && (status != rawWinner || (status != "shadow-only" && status != "direct-only"))) {
				t.Errorf("R53_P1_ROW_MISMATCH %s line=%d outcome=%s raw_winner=%s", cut, line, status, rawWinner)
			}
		}
	}
	if *events[2].Moves < 4 {
		t.Errorf("R53_P1_PASS_COUNT: actual pass-wide moves=%d, expected at least four", *events[2].Moves)
	}

	// Preserve all selected diagnostics before attempting full-stream transport.
	for _, stream := range fullCuts {
		require.NoError(t, stream.export(out), "R53_P1_FULL product %s", stream.cut)
	}
	t.Run("full-stream-transport", w3R53P1TestFullStream)
}

func w3R53P1Native(t *testing.T, manifest []byte, files map[string]string) (map[string]w3R53P1Rows, map[string]w3R53P1Rows) {
	t.Helper()
	var transfer struct {
		Schema string `json:"schema"`
		Phase string `json:"phase"`
		ArchiveSHA string `json:"archive_sha256"`
		ArchiveBytes int `json:"archive_bytes"`
		Files map[string]string `json:"files"`
	}
	stamp, err := os.ReadFile(w3R53P1NativeDir + ".sha256")
	require.NoError(t, err)
	require.Equal(t, w3R53P1TransferSHA+"\n", string(stamp))
	raw := w3R53MiniReadJSON(t, filepath.Join(w3R53P1NativeDir, "transfer.json"), &transfer)
	require.Equal(t, w3R53P1TransferSHA, fmt.Sprintf("%x", sha256.Sum256(raw)))
	require.Equal(t, "w3-bplus-ci-fixture-transfer/1", transfer.Schema)
	require.Equal(t, "native", transfer.Phase)
	require.Equal(t, "e9c89f91709c8debc5ade82d0eb2790c3183aea169c5f85210844f7961e93a1a", transfer.ArchiveSHA)
	require.Equal(t, 3417, transfer.ArchiveBytes)
	require.Len(t, transfer.Files, 9)
	read := func(name string) []byte {
		t.Helper()
		rel := w3R53P1Fixture + "/" + name
		b, err := os.ReadFile(filepath.Join(w3R53P1NativeDir, rel))
		require.NoError(t, err)
		require.Equal(t, transfer.Files[rel], fmt.Sprintf("%x", sha256.Sum256(b)), rel)
		return b
	}
	require.Equal(t, manifest, read("manifest.json"))
	observed := make(map[string]map[string]w3R53P1Rows)
	var binary []byte
	for _, route := range []string{"shadow", "direct"} {
		arm := "ORACLE-" + strings.ToUpper(route)
		var receipt struct {
			Corpus string `json:"corpus"`
			Scope string `json:"scope"`
			Commit string `json:"commit"`
			Revision string `json:"revision"`
			ManifestSHA string `json:"manifest_sha256"`
			Requested string `json:"requested_path"`
			Shadow *bool `json:"shadow"`
			Drained *int `json:"drained_edges"`
			Cuts []string `json:"p1_cuts"`
			ExternalCalls int `json:"p1_external_calls"`
			Accepted int `json:"accepted_files"`
			Admitted int `json:"admitted_files"`
			Parsed int `json:"parsed_files"`
			AdmittedLanguages map[string]int `json:"admitted_languages"`
			ParsedLanguages map[string]int `json:"parsed_languages"`
			Streams map[string]struct {
				Rows int `json:"rows"`
				SHA string `json:"sha256"`
			} `json:"streams"`
		}
		require.NoError(t, json.Unmarshal(read(arm+".native-receipt.json"), &receipt))
		require.Equal(t, w3R53MiniCorpus, receipt.Corpus)
		require.Equal(t, "supported", receipt.Scope)
		require.Equal(t, w3R53MiniCommit, receipt.Commit)
		require.Equal(t, "1a742a090f940dfcd9469f7bebda56352fc5edf3", receipt.Revision)
		require.Equal(t, w3R53P1ManifestSHA, receipt.ManifestSHA)
		require.Equal(t, route, receipt.Requested)
		require.NotNil(t, receipt.Shadow)
		require.Equal(t, route == "shadow", *receipt.Shadow)
		require.NotNil(t, receipt.Drained)
		b := read(arm+".binary.sha256")
		if route == "shadow" {
			require.Equal(t, 15962, *receipt.Drained)
			binary = b
			require.Regexp(t, `^[a-f0-9]{64}  [^\n]+\n$`, string(binary))
		} else {
			require.Zero(t, *receipt.Drained)
			require.Equal(t, binary, b)
		}
		require.Equal(t, []string{w3R53P1Raw, "after-main", "pre-framework-1", "post-frameworks", w3R53P1Pre, w3R53P1Post, "publication"}, receipt.Cuts)
		require.Equal(t, 391, receipt.ExternalCalls)
		require.Equal(t, 2, receipt.Accepted)
		require.Equal(t, 2, receipt.Admitted)
		require.Equal(t, 2, receipt.Parsed)
		require.Equal(t, map[string]int{"go": 2}, receipt.AdmittedLanguages)
		require.Equal(t, map[string]int{"go": 2}, receipt.ParsedLanguages)
		accepted := read(arm+".accepted-inputs.ndjson")
		w3R53P1Accepted(t, accepted, files)
		require.Equal(t, 2, receipt.Streams["accepted-inputs"].Rows)
		require.Equal(t, receipt.Streams["accepted-inputs"].SHA, fmt.Sprintf("%x", sha256.Sum256(accepted)))
		var cuts []w3R53P1Cut
		require.NoError(t, json.Unmarshal(read(arm+".json"), &cuts))
		require.Len(t, cuts, 3)
		byCut := make(map[string]w3R53P1Rows)
		for i, name := range []string{w3R53P1Raw, w3R53P1Pre, w3R53P1Post} {
			require.Equal(t, name, cuts[i].Cut)
			require.Equal(t, []int{17401, 19497, 19495}[i], receipt.Streams[name].Rows)
			require.Len(t, cuts[i].Rows, []int{1, 6, 5}[i])
			require.Regexp(t, `^[a-f0-9]{64}$`, receipt.Streams[name].SHA)
			rows := make(w3R53P1Rows)
			seen := make(map[w3R53P1Key]bool)
			for _, row := range cuts[i].Rows {
				w3R53P1Collect(t, name, row, rows, seen)
			}
			require.Len(t, seen, len(cuts[i].Rows), arm+"/"+name+" selected inventory")
			w3R53P1Sort(rows)
			for _, line := range w3R53P1Lines(name) {
				require.True(t, w3R53P1KeysOK(t, name, line, rows[line]), "%s/%s/%d required native keys", arm, name, line)
			}
			byCut[name] = rows
		}
		observed[route] = byCut
	}
	return observed["shadow"], observed["direct"]
}

func w3R53P1Accepted(t *testing.T, data []byte, files map[string]string) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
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
	// The module may be consumed as module support rather than a parser source.
	for path, digest := range files {
		if path != "go.mod" {
			require.Equal(t, digest, seen[path], "missing accepted Go source: %s", path)
		}
	}
}

func w3R53P1Stream(t *testing.T, path string, read func(*json.Decoder) error) (string, int) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	h := sha256.New()
	limited := &io.LimitedReader{R: f, N: w3R53P1FullMaxBytes + 1}
	dec := json.NewDecoder(io.TeeReader(limited, h))
	count := 0
	for {
		err := read(dec)
		require.Positive(t, limited.N, "%s exceeds %d stream bytes", path, w3R53P1FullMaxBytes)
		if err == io.EOF {
			return fmt.Sprintf("%x", h.Sum(nil)), count
		}
		require.NoError(t, err, "%s row %d", path, count+1)
		count++
		require.LessOrEqual(t, count, w3R53P1FullMaxRows, "%s stream rows", path)
	}
}

func w3R53P1Lines(cut string) []int {
	if cut == w3R53P1Raw {
		return []int{45}
	}
	return []int{21, 32, 33, 44, 45}
}

func w3R53P1ReadKey(t *testing.T, raw json.RawMessage) w3R53P1Key {
	t.Helper()
	var parts []json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &parts))
	require.Len(t, parts, 5)
	var key w3R53P1Key
	for i, dst := range []*string{&key.From, &key.Kind, &key.To, &key.File} {
		require.NoError(t, json.Unmarshal(parts[i], dst))
	}
	require.NoError(t, json.Unmarshal(parts[4], &key.Line))
	return key
}

// Apply the same target-family selector as the native fixture. Retain any old
// or new zap (or time control) targets and unexpected external-call keys.
func w3R53P1Collect(t *testing.T, cut string, row []json.RawMessage, rows w3R53P1Rows, seen map[w3R53P1Key]bool) {
	t.Helper()
	require.Len(t, row, 3)
	if string(row[0]) != `"E"` {
		return
	}
	key := w3R53P1ReadKey(t, row[1])
	if key.Kind != "calls" || key.File != w3R53P1File || !slices.Contains(w3R53P1Lines(cut), key.Line) {
		return
	}
	family := "go.uber.org/zap"
	if key.Line == 21 {
		family = "::time"
	}
	if !strings.Contains(key.To, family) && !strings.HasPrefix(key.To, "external-call::") {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(row[2]))
	dec.UseNumber() // Never round confidence bits through float64.
	var payload map[string]any
	require.NoError(t, dec.Decode(&payload))
	require.IsType(t, json.Number(""), payload["confidence_bits"])
	require.Contains(t, payload, "meta")
	require.Equal(t, key.From, payload["from"])
	require.Equal(t, key.Kind, payload["kind"])
	require.Equal(t, key.To, payload["to"])
	require.Equal(t, key.File, payload["file_path"])
	require.Equal(t, json.Number(fmt.Sprint(key.Line)), payload["line"])
	require.NotContains(t, seen, key, "%s duplicate full edge key", cut)
	seen[key] = true
	rows[key.Line] = append(rows[key.Line], w3R53P1JSON(t, []any{"E", []any{key.From, key.Kind, key.To, key.File, key.Line}, payload}))
}

func w3R53P1Sort(rows w3R53P1Rows) {
	for _, site := range rows {
		slices.SortFunc(site, func(a, b json.RawMessage) int { return bytes.Compare(a, b) })
	}
}

func w3R53P1JSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(value)
	require.NoError(t, err)
	return b
}

func w3R53P1KeysOK(t *testing.T, cut string, line int, rows []json.RawMessage) bool {
	t.Helper()
	caller := "Indexer.finishApplyLaps"
	if line == 21 {
		caller = "Indexer.startApplyLaps"
	} else if line == 32 || line == 33 {
		caller = "Indexer.applyLap"
	}
	var targets []string
	switch {
	case cut == w3R53P1Raw:
		targets = []string{"unresolved::extern::go.uber.org/zap::Int"}
	case line == 21:
		targets = []string{"stdlib::time::Now"}
	case cut == w3R53P1Post:
		targets = []string{"external-call::dep::go.uber.org/zap"}
	default:
		for _, symbol := range map[int][]string{32: {"Float64"}, 33: {"Int64"}, 44: {"Int", "String"}, 45: {"Int"}}[line] {
			targets = append(targets, "dep::go.uber.org/zap::"+symbol)
		}
	}
	if len(rows) != len(targets) {
		return false
	}
	var got []string
	for _, row := range rows {
		var full []json.RawMessage
		require.NoError(t, json.Unmarshal(row, &full))
		key := w3R53P1ReadKey(t, full[1])
		if key.From != w3R53P1File+"::"+caller || key.Line != line {
			return false
		}
		got = append(got, key.To)
	}
	slices.Sort(got)
	return slices.Equal(targets, got)
}

func w3R53P1Outcome(product, shadow, direct []json.RawMessage) string {
	s, d := reflect.DeepEqual(product, shadow), reflect.DeepEqual(product, direct)
	switch {
	case len(product) == 0:
		return "no-rows"
	case s && d:
		return "matches-both"
	case s:
		return "shadow-only"
	case d:
		return "direct-only"
	default:
		return "differs-from-both"
	}
}

func w3R53P1NonNil(rows []json.RawMessage) []json.RawMessage {
	if rows == nil {
		return []json.RawMessage{}
	}
	return rows
}
