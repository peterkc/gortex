// R51 D26 native calibration in a disposable Linux CI tree.
package indexer

import (
	"bufio"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"path"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

const (
	w3CINativeD26Commit = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
	w3CINativeD26Tree = "80d872c9046d97633f2e2a2b380d7a2646b0eaaa"
	w3CINativeD26ManifestSHA = "8d9687c86a45111d8b4f6e83f733387497ff6732d3946e839c2e67dd629eb79a"
	w3CINativeD26QueriesSHA = "66c25de374996ceecb15827d235b200d3e92d36564689b1cd9a20da74c4a0f19"
	w3CINativeD26Files = 7805
	w3CINativeD26Origin = "https://github.com/peterkc/gortex.git"
)

//go:embed testdata/w3-ci-d26-supported-manifest.json
var w3CINativeD26Manifest []byte

//go:embed testdata/w3-ci-d26-profile-queries.json
var w3CINativeD26Queries []byte

func w3CINativeD26Disk(t *testing.T, stage, path string) {
	t.Helper()
	var st syscall.Statfs_t
	require.NoError(t, syscall.Statfs(path, &st), "INCONCLUSIVE disk stat")
	fmt.Printf("R51_CALIBRATION_DISK stage=%s free_bytes=%d free_inodes=%d\n", stage, uint64(st.Bavail)*uint64(st.Bsize), st.Ffree)
}

func w3CINativeD26TreeCheck(root string, files map[string]string) error {
	seen := map[string]bool{}
	dirs := map[string]bool{".": true}
	for rel := range files {
		if !fs.ValidPath(rel) || rel == "." { return fmt.Errorf("invalid bound path %q", rel) }
		for d := filepath.Dir(rel); !dirs[d]; d = filepath.Dir(d) { dirs[d] = true }
	}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil { return err }
		rel, err := filepath.Rel(root, path)
		if err != nil { return err }
		if entry.IsDir() && dirs[rel] { return nil }
		want, ok := files[rel]
		if !ok || !entry.Type().IsRegular() || seen[rel] { return fmt.Errorf("unexpected path %q", rel) }
		data, err := os.ReadFile(path)
		if err != nil { return err }
		if fmt.Sprintf("%x", sha256.Sum256(data)) != want { return fmt.Errorf("changed corpus bytes %q", rel) }
		seen[rel] = true
		return nil
	})
	if err != nil { return err }
	if len(seen) != len(files) { return fmt.Errorf("corpus file count %d != %d", len(seen), len(files)) }
	return nil
}

type w3D26StreamSize struct {
	Rows uint64 `json:"rows"`
	Bytes int64 `json:"bytes"`
}

type w3D26ArmCounts struct {
	Mode string `json:"mode"`
	ActualRoute string `json:"actual_route"`
	DecisionSHA string `json:"route_decision_sha256"`
	DrainedEdges uint64 `json:"drained_edges"`
	WallNS int64 `json:"wall_ns"`
	ReceiptBytes int `json:"receipt_bytes"`
	CaptureRows uint64 `json:"capture_rows"`
	CaptureBytes int64 `json:"capture_bytes"`
	LineageEvents uint64 `json:"lineage_events"`
	LineageRows uint64 `json:"lineage_rows"`
	LineageBytes uint64 `json:"lineage_bytes"`
	LineageMaxRowBytes int `json:"lineage_max_row_bytes"`
	Streams map[string]w3D26StreamSize `json:"streams"`
}

func TestR51CalibrationNativeSupportedPair(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^"+t.Name()+"$" {
		t.Skip("native D26 calibration requires the exact standalone selector")
	}
	deadline, ok := t.Deadline()
	require.True(t, ok, "INCONCLUSIVE missing test deadline")
	if time.Until(deadline) < 30*time.Minute {
		t.Skip("not the primary calibration run (the workflow diagnostic has five minutes)")
	}
	terminal := false
	defer func() {
		if !terminal {
			t.Error("R51_CALIBRATION INCONCLUSIVE: no checked pair; see original failure")
		}
	}()
	require.Equal(t, "arm64", runtime.GOARCH)
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer cancel()
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "GORTEX_") || strings.HasPrefix(key, "W3_") {
			require.NoError(t, os.Unsetenv(key))
			t.Cleanup(func() { _ = os.Setenv(key, value) })
		}
	}
	tmp := t.TempDir()
	for _, name := range []string{"home", "config", "data", "state", "tmp", "cache", "fixture-git", "gortex"} {
		require.NoError(t, os.Mkdir(filepath.Join(tmp, name), 0o700))
	}
	for key, value := range map[string]string{
		"HOME": filepath.Join(tmp, "home"), "XDG_CONFIG_HOME": filepath.Join(tmp, "config"),
		"XDG_DATA_HOME": filepath.Join(tmp, "data"), "XDG_STATE_HOME": filepath.Join(tmp, "state"),
		"XDG_CACHE_HOME": filepath.Join(tmp, "cache"), "TMPDIR": filepath.Join(tmp, "tmp"),
		"GOTMPDIR": filepath.Join(tmp, "tmp"), "GOMAXPROCS": "8", "LC_ALL": "C",
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_NO_REPLACE_OBJECTS": "1", "GIT_TERMINAL_PROMPT": "0",
		"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off", "GOVCS": "*:off",
		"GORTEX_PARSER_ISOLATION": "0", "W3_CORPUS": "gortex", "W3_SCOPE": "supported",
		"W3_NATIVE_PATH": "auto", "W3_SPILL_BYTES": "1048576",
	} {
		t.Setenv(key, value)
	}
	oldProcs := runtime.GOMAXPROCS(8)
	t.Cleanup(func() { runtime.GOMAXPROCS(oldProcs) })

	require.Equal(t, w3CINativeD26ManifestSHA, fmt.Sprintf("%x", sha256.Sum256(w3CINativeD26Manifest)))
	require.Equal(t, w3CINativeD26QueriesSHA, fmt.Sprintf("%x", sha256.Sum256(w3CINativeD26Queries)))
	var m w3NativeManifest
	require.NoError(t, json.Unmarshal(w3CINativeD26Manifest, &m))
	require.Equal(t, w3CINativeD26Commit, m.Commit)
	require.Equal(t, "gortex", m.Corpus)
	require.Equal(t, "supported", m.Scope)
	require.Len(t, m.Files, w3CINativeD26Files)
	root, gitRoot := filepath.Join(tmp, "gortex"), filepath.Join(tmp, "fixture-git")
	git := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = gitRoot
		cmd.Stdin = strings.NewReader(stdin)
		b, err := cmd.CombinedOutput()
		require.NoError(t, err, "INCONCLUSIVE corpus git %s: %s", args[0], b)
		return strings.TrimSpace(string(b))
	}
	git("", "init", "-q", "--template=")
	git("", "fetch", "--no-tags", "--depth=1", w3CINativeD26Origin, w3CINativeD26Commit)
	require.Equal(t, w3CINativeD26Commit, git("", "rev-parse", "FETCH_HEAD"))
	require.Equal(t, w3CINativeD26Tree, git("", "rev-parse", "FETCH_HEAD^{tree}"))
	git("", "read-tree", w3CINativeD26Commit)
	require.Equal(t, w3CINativeD26Tree, git("", "write-tree"))
	var inputPaths strings.Builder
	for rel := range m.Files {
		require.True(t, fs.ValidPath(rel) && rel != "." && !strings.ContainsRune(rel, 0))
		inputPaths.WriteString(rel)
		inputPaths.WriteByte(0)
	}
	git(inputPaths.String(), "checkout-index", "--stdin", "-z", "--prefix="+root+string(os.PathSeparator))
	require.NoError(t, w3CINativeD26TreeCheck(root, m.Files))
	require.NoError(t, os.RemoveAll(gitRoot))
	manifest := filepath.Join(tmp, "manifest.json")
	require.NoError(t, os.WriteFile(manifest, w3CINativeD26Manifest, 0o600))
	t.Setenv("W3_ROOT", root)
	t.Setenv("W3_MANIFEST", manifest)

	// Retained from the shadow rerun as refusal ceilings, not a size prediction.
	limits := graph.R51Limits{Rows: 32_000_000, Bytes: 32 << 30, RowBytes: 16 << 20}
	var arms [2]w3D26ArmCounts
	var cal [2]w3NativeCalibration
	for i, mode := range []string{"off", "on"} {
		cal[i].on = mode == "on"
		require.True(t, t.Run(mode, func(t *testing.T) {
			arm := t.TempDir()
			out := filepath.Join(arm, "out")
			require.NoError(t, os.Mkdir(out, 0o700))
			t.Setenv("W3_OUT", out)
			if cal[i].on {
				queries := filepath.Join(arm, "queries.json")
				limitsPath := filepath.Join(arm, "lineage-limits.json")
				b, err := json.Marshal(limits)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(limitsPath, b, 0o600))
				require.NoError(t, os.WriteFile(queries, w3CINativeD26Queries, 0o600))
				t.Setenv("W3_R51_LINEAGE_LIMITS", limitsPath)
				t.Setenv("W3_R51_CL", "1")
				t.Setenv("W3_PROFILE", "full")
				t.Setenv("W3_PROFILE_QUERIES", queries)
			}
			w3CINativeD26Disk(t, mode+"-before", out)
			w3RunNativeLanguageProjection(t, ctx, &cal[i])
			require.NoError(t, w3CINativeD26TreeCheck(root, m.Files))
			arms[i] = w3D26ReadArm(t, ctx, out, mode, cal[i], limits)
			w3CINativeD26Disk(t, mode+"-complete", out)
		}))
	}
	require.Equal(t, arms[0].ActualRoute, arms[1].ActualRoute, "INCONCLUSIVE different auto routes")
	require.Equal(t, arms[0].DecisionSHA, arms[1].DecisionSHA, "INCONCLUSIVE different route decision inputs")
	require.Equal(t, cal[0].inputSHA, cal[1].inputSHA, "INCONCLUSIVE different admitted, accepted or parsed input identities")
	require.NoError(t, ctx.Err(), "INCONCLUSIVE calibration deadline")
	marker, err := json.Marshal(map[string]any{
		"revision": w3NativeRevision, "scope": m.Scope, "corpus": m.Corpus, "commit": m.Commit,
		"manifest_sha256": w3CINativeD26ManifestSHA, "fixture_files": len(m.Files), "matched_input_sha256": cal[0].inputSHA,
		"requested_route": "auto", "goos": runtime.GOOS, "goarch": runtime.GOARCH,
		"shadow_route_caps": map[string]any{"files": shadowMaxFileCount(), "input_bytes": shadowMaxBytes(),
			"process_budget_bytes": shadowProcessBudgetBytes(), "max_concurrent": shadowMaxConcurrent()},
		"lineage_caps": limits, "arms": arms,
	})
	require.NoError(t, err)
	terminal = true
	fmt.Printf("R51_CALIBRATION %s\n", marker)
}

func w3D26ReadArm(t *testing.T, ctx context.Context, out, mode string, cal w3NativeCalibration, limits graph.R51Limits) w3D26ArmCounts {
	t.Helper()
	require.Positive(t, cal.wall, "INCONCLUSIVE producer timing")
	require.Len(t, cal.routeSHA, 64, "INCONCLUSIVE missing route decision digest")
	require.Len(t, cal.inputSHA, 64, "INCONCLUSIVE missing input identity digest")
	b, err := os.ReadFile(filepath.Join(out, "native-receipt.json"))
	require.NoError(t, err)
	var receipt struct {
		Revision string `json:"revision"`
		Commit string `json:"commit"`
		Corpus string `json:"corpus"`
		Scope string `json:"scope"`
		ManifestSHA string `json:"manifest_sha256"`
		RequestedPath string `json:"requested_path"`
		Shadow *bool `json:"shadow"`
		DrainedEdges *uint64 `json:"drained_edges"`
		Selected bool `json:"k3_selected"`
		Stop string `json:"stop"`
		LineageSHA string `json:"r51_lineage_sha256"`
		Streams map[string]struct { SHA256 string `json:"sha256"`; Rows uint64 `json:"rows"` } `json:"streams"`
	}
	require.NoError(t, json.Unmarshal(b, &receipt), "INCONCLUSIVE invalid native receipt")
	require.Equal(t, w3NativeRevision, receipt.Revision)
	require.Equal(t, w3CINativeD26Commit, receipt.Commit)
	require.Equal(t, "gortex", receipt.Corpus)
	require.Equal(t, "supported", receipt.Scope)
	require.Equal(t, w3CINativeD26ManifestSHA, receipt.ManifestSHA)
	require.Equal(t, "auto", receipt.RequestedPath)
	require.NotNil(t, receipt.Shadow)
	require.NotNil(t, receipt.DrainedEdges)
	require.Equal(t, *receipt.Shadow, *receipt.DrainedEdges > 0)
	require.False(t, receipt.Selected)
	require.Empty(t, receipt.Stop)
	for _, name := range []string{"accepted-inputs", "raw-admission", "native-raw-row-receipts", "native-raw-live", "native-k3-trace", "native-k3-typed", "publication"} {
		stream, ok := receipt.Streams[name]
		require.True(t, ok, "INCONCLUSIVE missing stream %s", name)
		require.Positive(t, stream.Rows, "INCONCLUSIVE empty stream %s", name)
	}
	for _, name := range []string{"c5-native-raw", "c5-native-sqlite", "c5-rank", "r51-cl-native-checked", "r51-cl-native-publication"} {
		_, ok := receipt.Streams[name]
		require.Equal(t, cal.on, ok, "INCONCLUSIVE instrumentation boundary %s", name)
	}

	counts := w3D26ArmCounts{Mode: mode, ActualRoute: "direct", DecisionSHA: cal.routeSHA, DrainedEdges: *receipt.DrainedEdges,
		WallNS: cal.wall.Nanoseconds(), ReceiptBytes: len(b), Streams: map[string]w3D26StreamSize{}}
	if *receipt.Shadow {
		counts.ActualRoute = "shadow"
	}
	add := func(name string, rows uint64, bytes int64) {
		_, duplicate := counts.Streams[name]
		require.False(t, duplicate, "INCONCLUSIVE duplicate capture %s", name)
		counts.Streams[name] = w3D26StreamSize{Rows: rows, Bytes: bytes}
		counts.CaptureRows += rows
		counts.CaptureBytes += bytes
	}
	for name, stream := range receipt.Streams {
		require.True(t, name != "." && fs.ValidPath(name) && path.Base(name) == name)
		require.Len(t, stream.SHA256, 64)
		if !cal.on {
			require.False(t, strings.HasPrefix(name, "c5-") || strings.HasPrefix(name, "r51-cl-"), "INCONCLUSIVE OFF capture %s", name)
		}
		add(name+".ndjson", stream.Rows, w3CalibrationFileBytes(t, filepath.Join(out, name+".ndjson")))
	}
	const journal = "r51-native-lineage.ndjson"
	const rank = "profile-ranks.ndjson"
	if cal.on {
		require.Equal(t, counts.ActualRoute, cal.lineageHeader.Route)
		require.Equal(t, cal.routeSHA, cal.lineageHeader.Selection)
		rankPath := filepath.Join(out, rank)
		size := w3CalibrationFileBytes(t, rankPath)
		require.Less(t, size, int64(1<<20), "INCONCLUSIVE oversize rank output")
		rows, err := os.ReadFile(rankPath)
		require.NoError(t, err)
		var queries []struct{ ID string }
		require.NoError(t, json.Unmarshal(w3CINativeD26Queries, &queries))
		lines := strings.Split(string(rows), "\n")
		require.Len(t, lines, len(queries)+1, "INCONCLUSIVE rank row count")
		require.Empty(t, lines[len(lines)-1], "INCONCLUSIVE rank close")
		for i, q := range queries {
			var row []json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(lines[i]), &row))
			require.Len(t, row, 3)
			var id string
			require.NoError(t, json.Unmarshal(row[1], &id))
			require.Equal(t, q.ID, id)
		}
		add(rank, uint64(len(queries)), size)
		counts.LineageRows, counts.LineageBytes, counts.LineageMaxRowBytes = w3CalibrationLineage(t, ctx, filepath.Join(out, journal), cal.lineageHeader, limits, receipt.LineageSHA)
		counts.LineageEvents = counts.LineageRows - 2
		add(journal, counts.LineageRows, int64(counts.LineageBytes))
	} else {
		require.Empty(t, receipt.LineageSHA)
	}
	// The producer's receipt is exhaustive for its streams. Reject an uncounted
	// NDJSON file, including any rank/lineage file in OFF mode.
	require.NoError(t, filepath.WalkDir(out, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(entry.Name(), ".ndjson") {
			if _, ok := counts.Streams[entry.Name()]; !ok || filepath.Dir(path) != out || !entry.Type().IsRegular() {
				return fmt.Errorf("INCONCLUSIVE uncounted capture %s", path)
			}
		}
		return nil
	}))
	return counts
}

func w3CalibrationFileBytes(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Lstat(path)
	require.NoError(t, err, "INCONCLUSIVE missing capture")
	require.True(t, st.Mode().IsRegular() && st.Size() > 0, "INCONCLUSIVE empty or nonregular capture")
	return st.Size()
}

// Read a bounded envelope only. Event payloads never go to test output.
func w3CalibrationLineage(t *testing.T, ctx context.Context, path string, header graph.R51Header, limits graph.R51Limits, wantSHA string) (uint64, uint64, int) {
	t.Helper()
	size := uint64(w3CalibrationFileBytes(t, path))
	require.Less(t, size, limits.Bytes, "INCONCLUSIVE lineage byte cap")
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	hash := sha256.New()
	r := bufio.NewReaderSize(io.TeeReader(f, hash), limits.RowBytes+1)
	var rows, bytes, events uint64
	var maxRow int
	closed := false
	counts := map[string]map[string]uint64{}
	for {
		require.NoError(t, ctx.Err(), "INCONCLUSIVE lineage read deadline")
		line, err := r.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		require.True(t, err == nil && len(line) < limits.RowBytes && !closed, "INCONCLUSIVE lineage row cap or invalid closure")
		rows++
		bytes += uint64(len(line))
		maxRow = max(maxRow, len(line))
		var row struct {
			Type string `json:"type"`
			Schema string `json:"schema"`
			Binding graph.R51Header `json:"binding"`
			Limits graph.R51Limits `json:"limits"`
			Seq uint64 `json:"seq"`
			Producer string `json:"producer"`
			Op string `json:"op"`
			Events uint64 `json:"events"`
			Counts map[string]map[string]uint64 `json:"counts"`
			Windows *uint64 `json:"windows"`
		}
		require.True(t, json.Unmarshal(line, &row) == nil, "INCONCLUSIVE invalid lineage envelope")
		switch row.Type {
		case "header":
			require.True(t, rows == 1 && row.Schema == "w3-r51-native-lineage/v1" && row.Binding == header && row.Limits == limits, "INCONCLUSIVE lineage header identity")
		case "event":
			events++
			require.True(t, rows == events+1 && row.Seq == events && events < limits.Rows && row.Producer != "" && row.Op != "", "INCONCLUSIVE lineage row cap or event identity")
			if counts[row.Producer] == nil {
				counts[row.Producer] = map[string]uint64{}
			}
			counts[row.Producer][row.Op]++
		case "footer":
			require.True(t, events > 0 && rows == events+2 && row.Events == events && row.Windows != nil, "INCONCLUSIVE lineage footer identity")
			for producer, ops := range counts {
				require.Equal(t, len(ops), len(row.Counts[producer]), "INCONCLUSIVE lineage footer op count")
				for op, count := range ops {
					require.Equal(t, count, row.Counts[producer][op], "INCONCLUSIVE lineage footer op total")
				}
			}
			require.Equal(t, len(counts), len(row.Counts), "INCONCLUSIVE lineage footer producer count")
			closed = true
		default:
			t.Fatal("INCONCLUSIVE unknown lineage envelope type")
		}
	}
	require.True(t, closed && bytes == size && wantSHA == fmt.Sprintf("%x", hash.Sum(nil)), "INCONCLUSIVE incomplete lineage journal or digest mismatch")
	return rows, bytes, maxRow
}
