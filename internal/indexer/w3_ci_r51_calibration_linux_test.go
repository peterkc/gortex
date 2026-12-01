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
	w3CINativeD26ManifestSHA = "efaf8d6819db21a98ce08b19c49326cd0212e96000426d616310d9697a09b83b"
	w3CINativeD26QueriesSHA = "66c25de374996ceecb15827d235b200d3e92d36564689b1cd9a20da74c4a0f19"
	w3CINativeD26Origin = "https://github.com/peterkc/gortex.git"
)

//go:embed testdata/w3-ci-d26-mixed-manifest.json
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
		if rel == ".git" && entry.IsDir() { return filepath.SkipDir }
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

func TestR51GapCalibrationNativeDirectOn(t *testing.T) {
	w3CINativeD26Run(t, "direct", true)
}

func TestR51GapCalibrationNativeDirectOff(t *testing.T) {
	w3CINativeD26Run(t, "direct", false)
}

func TestR51GapCalibrationNativeShadowOn(t *testing.T) {
	w3CINativeD26Run(t, "shadow", true)
}

func TestR51GapCalibrationNativeShadowOff(t *testing.T) {
	w3CINativeD26Run(t, "shadow", false)
}

func w3CINativeD26Run(t *testing.T, route string, on bool) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^"+t.Name()+"$" {
		t.Skip("native D26 pilot requires the exact standalone selector")
	}
	terminal := false
	defer func() {
		if !terminal { t.Error("W3_CI_NATIVE_D26 INCONCLUSIVE missing checked terminal route; see original failure") }
	}()
	tmp := t.TempDir()
	deadline, ok := t.Deadline()
	require.True(t, ok, "INCONCLUSIVE missing test deadline")
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer cancel()
	warning := time.AfterFunc(time.Until(deadline.Add(-5*time.Second)), func() {
		fmt.Fprintln(os.Stderr, "W3_CI_NATIVE_D26 INCONCLUSIVE test deadline imminent; no completion receipt")
	})
	defer warning.Stop()
	for _, name := range []string{"home", "config", "data", "state", "tmp", "cache", "gortex", "out"} {
		require.NoError(t, os.Mkdir(filepath.Join(tmp, name), 0o700), "INCONCLUSIVE isolated state")
	}
	root, out := filepath.Join(tmp, "gortex"), filepath.Join(tmp, "out")
	manifest, queries := filepath.Join(tmp, "manifest.json"), filepath.Join(tmp, "queries.json")
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "GORTEX_") || strings.HasPrefix(key, "W3_") {
			require.NoError(t, os.Unsetenv(key), "INCONCLUSIVE environment setup")
			t.Cleanup(func() { _ = os.Setenv(key, value) })
		}
	}
	oldProcs := runtime.GOMAXPROCS(8)
	t.Cleanup(func() { runtime.GOMAXPROCS(oldProcs) })
	for key, value := range map[string]string{
		"HOME": filepath.Join(tmp, "home"), "XDG_CONFIG_HOME": filepath.Join(tmp, "config"),
		"XDG_DATA_HOME": filepath.Join(tmp, "data"), "XDG_STATE_HOME": filepath.Join(tmp, "state"),
		"XDG_CACHE_HOME": filepath.Join(tmp, "cache"), "TMPDIR": filepath.Join(tmp, "tmp"),
		"GOTMPDIR": filepath.Join(tmp, "tmp"), "GOMAXPROCS": "8", "LC_ALL": "C",
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_NO_REPLACE_OBJECTS": "1", "GIT_TERMINAL_PROMPT": "0",
		"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off", "GOVCS": "*:off",
		"GORTEX_PARSER_ISOLATION": "0", "W3_ROOT": root, "W3_OUT": out, "W3_MANIFEST": manifest,
		"W3_CORPUS": "gortex", "W3_SCOPE": "mixed", "W3_NATIVE_PATH": route,
		"W3_SPILL_BYTES": "1048576",
	} { t.Setenv(key, value) }
	w3CINativeD26Disk(t, "setup", tmp)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		b, err := cmd.CombinedOutput()
		require.NoError(t, err, "INCONCLUSIVE corpus git %s", args[0])
		return strings.TrimSpace(string(b))
	}
	git("init", "-q", "--template=")
	git("remote", "add", "origin", w3CINativeD26Origin)
	git("fetch", "--no-tags", "--depth=1", "origin", w3CINativeD26Commit)
	require.Equal(t, w3CINativeD26Commit, git("rev-parse", "FETCH_HEAD"))
	git("-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", w3CINativeD26Commit)
	require.Equal(t, w3CINativeD26Commit, git("rev-parse", "HEAD"))
	require.Equal(t, w3CINativeD26Tree, git("rev-parse", "HEAD^{tree}"))
	require.Equal(t, w3CINativeD26Tree, git("write-tree"))
	require.Equal(t, w3CINativeD26ManifestSHA, fmt.Sprintf("%x", sha256.Sum256(w3CINativeD26Manifest)))
	require.Equal(t, w3CINativeD26QueriesSHA, fmt.Sprintf("%x", sha256.Sum256(w3CINativeD26Queries)))
	var m w3NativeManifest
	require.NoError(t, json.Unmarshal(w3CINativeD26Manifest, &m))
	require.Equal(t, w3CINativeD26Commit, m.Commit)
	require.Equal(t, "gortex", m.Corpus)
	require.Equal(t, "mixed", m.Scope)
	require.Len(t, m.Files, 8117)
	require.NoError(t, w3CINativeD26TreeCheck(root, m.Files))
	require.NoError(t, os.WriteFile(manifest, w3CINativeD26Manifest, 0o600))
	require.NoError(t, os.WriteFile(queries, w3CINativeD26Queries, 0o600))
	// These are refusal bounds for this experiment, not production limits.
	limits := graph.R51Limits{Rows: 12_000_000, Bytes: 8 << 30, RowBytes: 16 << 20}
	if on && route == "shadow" {
		limits.Rows = 32_000_000
		limits.Bytes = 32 << 30
	}
	mode := "off"
	if on {
		mode = "on"
		limitsPath := filepath.Join(tmp, "lineage-limits.json")
		b, err := json.Marshal(limits)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(limitsPath, b, 0o600))
		t.Setenv("W3_R51_LINEAGE_LIMITS", limitsPath)
		t.Setenv("W3_R51_CL", "1")
		t.Setenv("W3_PROFILE", "full")
		t.Setenv("W3_PROFILE_QUERIES", queries)
	}
	cal := w3NativeCalibration{on: on}
	w3RunNativeLanguageProjection(t, ctx, &cal)
	require.NoError(t, w3CINativeD26TreeCheck(root, m.Files))
	require.Positive(t, cal.wall, "INCONCLUSIVE producer timing")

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
	require.True(t, json.Unmarshal(b, &receipt) == nil, "INCONCLUSIVE invalid native receipt")
	require.Equal(t, w3NativeRevision, receipt.Revision)
	require.Equal(t, m.Commit, receipt.Commit)
	require.Equal(t, m.Corpus, receipt.Corpus)
	require.Equal(t, m.Scope, receipt.Scope)
	require.Equal(t, w3CINativeD26ManifestSHA, receipt.ManifestSHA)
	require.Equal(t, route, receipt.RequestedPath)
	require.NotNil(t, receipt.Shadow)
	require.NotNil(t, receipt.DrainedEdges)
	require.Equal(t, route == "shadow", *receipt.Shadow)
	require.Equal(t, route == "shadow", *receipt.DrainedEdges > 0)
	require.False(t, receipt.Selected)
	require.Empty(t, receipt.Stop)
	for _, name := range []string{"accepted-inputs", "raw-admission", "native-raw-row-receipts", "native-raw-live", "native-k3-trace", "native-k3-typed", "native-contracts-before-write", "publication"} {
		stream, ok := receipt.Streams[name]
		require.True(t, ok, "INCONCLUSIVE missing stream %s", name)
		require.Positive(t, stream.Rows, "INCONCLUSIVE empty stream %s", name)
		require.Len(t, stream.SHA256, 64, "INCONCLUSIVE stream digest %s", name)
	}
	for _, name := range []string{"c5-native-raw", "c5-native-sqlite", "c5-rank", "r51-cl-native-checked", "r51-cl-native-publication"} {
		_, ok := receipt.Streams[name]
		require.Equal(t, on, ok, "INCONCLUSIVE instrumentation boundary %s", name)
	}

	var counts struct {
		Arm string `json:"arm"`
		Mode string `json:"mode"`
		CaptureVariant string `json:"capture_variant"`
		WallNS int64 `json:"wall_ns"`
		ReceiptBytes int `json:"receipt_bytes"`
		CaptureBytes int64 `json:"capture_bytes"`
		LineageRows uint64 `json:"lineage_rows"`
		LineageBytes uint64 `json:"lineage_bytes"`
		LineageMaxRowBytes int `json:"lineage_max_row_bytes"`
	}
	counts.Arm, counts.Mode = "native-" + route, mode
	counts.CaptureVariant = "r51-u1-gaps"
	counts.WallNS, counts.ReceiptBytes = cal.wall.Nanoseconds(), len(b)
	for name := range receipt.Streams {
		counts.CaptureBytes += w3CalibrationFileBytes(t, filepath.Join(out, name+".ndjson"))
	}
	journal := filepath.Join(out, "r51-native-lineage.ndjson")
	rank := filepath.Join(out, "profile-ranks.ndjson")
	if on {
		counts.CaptureBytes += w3CalibrationFileBytes(t, rank)
		counts.LineageRows, counts.LineageBytes, counts.LineageMaxRowBytes = w3CalibrationLineage(t, ctx, journal, cal.lineageHeader, limits, receipt.LineageSHA)
		counts.CaptureBytes += int64(counts.LineageBytes)
	} else {
		for _, path := range []string{journal, rank} {
			_, err := os.Lstat(path)
			require.ErrorIs(t, err, os.ErrNotExist, "INCONCLUSIVE off-mode capture")
		}
		require.Empty(t, receipt.LineageSHA)
	}
	require.NoError(t, ctx.Err(), "INCONCLUSIVE calibration deadline")
	w3CINativeD26Disk(t, "complete", tmp)
	marker, err := json.Marshal(counts)
	require.NoError(t, err)
	terminal = true
	fmt.Printf("R51_CALIBRATION %s\n", marker)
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
