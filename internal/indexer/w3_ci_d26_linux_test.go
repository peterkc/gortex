// R51 D26 Product calibration. Only for a disposable Linux CI test tree.
package indexer

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	w3CID26Commit        = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
	w3CID26Tree          = "80d872c9046d97633f2e2a2b380d7a2646b0eaaa"
	w3CID26ManifestSHA   = "efaf8d6819db21a98ce08b19c49326cd0212e96000426d616310d9697a09b83b"
	w3CID26QueriesSHA    = "66c25de374996ceecb15827d235b200d3e92d36564689b1cd9a20da74c4a0f19"
	w3CID26Origin        = "https://github.com/peterkc/gortex.git"
)

//go:embed testdata/w3-ci-d26-mixed-manifest.json
var w3CID26Manifest []byte

//go:embed testdata/w3-ci-d26-profile-queries.json
var w3CID26Queries []byte

func TestW3R51CalibrationProductOn(t *testing.T) {
	w3R51ProductCalibration(t, "on")
}

func TestW3R51CalibrationProductOff(t *testing.T) {
	w3R51ProductCalibration(t, "off")
}

func w3R51ProductCalibration(t *testing.T, mode string) {
	t.Helper()
	// The fork wrapper's conditional 5m diagnostic rerun must not start a producer.
	require.Equal(t, "1h30m0s", flag.Lookup("test.timeout").Value.String(), "INCONCLUSIVE: select the primary 90-minute job")
	var marker string
	t.Cleanup(func() {
		if !t.Failed() && marker != "" {
			fmt.Println(marker)
		}
	})
	deadline, ok := t.Deadline()
	require.True(t, ok, "INCONCLUSIVE missing test deadline")
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer cancel()
	tmp := t.TempDir()
	for _, name := range []string{"home", "config", "data", "state", "tmp", "cache", "gortex", "out"} {
		require.True(t, os.Mkdir(filepath.Join(tmp, name), 0o700) == nil, "INCONCLUSIVE create isolated state")
	}
	root, out := filepath.Join(tmp, "gortex"), filepath.Join(tmp, "out")
	manifest, queries := filepath.Join(tmp, "manifest.json"), filepath.Join(tmp, "queries.json")
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		// Match the VM's clean state. t.Setenv cannot unset a Git selector.
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "GORTEX_") || strings.HasPrefix(key, "W3_") {
			require.NoError(t, os.Unsetenv(key), "INCONCLUSIVE environment setup")
			t.Cleanup(func() { _ = os.Setenv(key, value) })
		}
	}
	oldProcs := runtime.GOMAXPROCS(8)
	t.Cleanup(func() { runtime.GOMAXPROCS(oldProcs) })
	cl := "0"
	if mode == "on" {
		cl = "1"
	}
	for key, value := range map[string]string{
		"HOME": filepath.Join(tmp, "home"), "XDG_CONFIG_HOME": filepath.Join(tmp, "config"),
		"XDG_DATA_HOME": filepath.Join(tmp, "data"), "XDG_STATE_HOME": filepath.Join(tmp, "state"),
		"XDG_CACHE_HOME": filepath.Join(tmp, "cache"), "TMPDIR": filepath.Join(tmp, "tmp"),
		"GOTMPDIR": filepath.Join(tmp, "tmp"), "GOMAXPROCS": "8", "LC_ALL": "C",
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_NO_REPLACE_OBJECTS": "1", "GIT_TERMINAL_PROMPT": "0",
		"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off", "GOVCS": "*:off",
		"GORTEX_PARSER_ISOLATION": "0", "W3_ROOT": root, "W3_OUT": out, "W3_MANIFEST": manifest,
		"W3_CORPUS": "gortex", "W3_SCOPE": "mixed", "W3_NATIVE_PATH": "auto", "W3_PROFILE": "full",
		"W3_PROFILE_QUERIES": queries, "W3_SPILL_BYTES": "1048576",
		"W3_R51_CALIBRATION": mode, "W3_R51_CL": cl,
	} {
		t.Setenv(key, value)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		b, err := cmd.CombinedOutput()
		require.True(t, err == nil, "INCONCLUSIVE corpus git %s", args[0])
		return strings.TrimSpace(string(b))
	}
	git("init", "-q", "--template=")
	git("remote", "add", "origin", w3CID26Origin)
	git("fetch", "--no-tags", "--depth=1", "origin", w3CID26Commit)
	require.Equal(t, w3CID26Commit, git("rev-parse", "FETCH_HEAD"), "INCONCLUSIVE fetched commit")
	git("-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", w3CID26Commit)
	require.Equal(t, w3CID26Commit, git("rev-parse", "HEAD"), "INCONCLUSIVE checkout commit")
	require.Equal(t, w3CID26Tree, git("rev-parse", "HEAD^{tree}"), "INCONCLUSIVE checkout tree")
	require.Equal(t, w3CID26Tree, git("write-tree"), "INCONCLUSIVE tracked index tree")
	require.Equal(t, w3CID26ManifestSHA, fmt.Sprintf("%x", sha256.Sum256(w3CID26Manifest)), "INCONCLUSIVE manifest digest")
	require.Equal(t, w3CID26QueriesSHA, fmt.Sprintf("%x", sha256.Sum256(w3CID26Queries)), "INCONCLUSIVE query digest")
	var m w3ProductManifest
	require.NoError(t, json.Unmarshal(w3CID26Manifest, &m), "INCONCLUSIVE manifest parse")
	require.Equal(t, w3CID26Commit, m.Commit, "INCONCLUSIVE manifest commit")
	require.Equal(t, "gortex", m.Corpus, "INCONCLUSIVE manifest corpus")
	require.Equal(t, "mixed", m.Scope, "INCONCLUSIVE manifest scope")
	require.Len(t, m.Files, 8117, "INCONCLUSIVE manifest file count")
	require.True(t, w3ProductCheckTree(ctx, root, m.Files) == nil, "INCONCLUSIVE corpus file inventory")
	require.True(t, os.WriteFile(manifest, w3CID26Manifest, 0o600) == nil, "INCONCLUSIVE write manifest")
	require.True(t, os.WriteFile(queries, w3CID26Queries, 0o600) == nil, "INCONCLUSIVE write queries")

	// Keep the worker's existing diagnostic buffer private and suppress ordinary
	// library log lines in the owner. Neither change alters the worker protocol.
	previousLog := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(previousLog) })
	started := time.Now()
	if !t.Run("produce", TestW3ProductProjection) {
		var st syscall.Statfs_t
		if syscall.Statfs(tmp, &st) == nil {
			t.Logf("INCONCLUSIVE Product producer failed: free_bytes=%d free_inodes=%d", uint64(st.Bavail)*uint64(st.Bsize), st.Ffree)
		}
		return
	}
	wallNS := time.Since(started).Nanoseconds()

	entries, err := os.ReadDir(out)
	require.True(t, err == nil, "INCONCLUSIVE evidence inventory")
	var receiptBytes, captureBytes int64
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		require.True(t, err == nil && info.Mode().IsRegular(), "INCONCLUSIVE non-regular evidence entry")
		name := entry.Name()
		seen[name] = info.Size() != 0
		if strings.HasPrefix(name, "r51-cl-product-") && strings.HasSuffix(name, ".ndjson.gz") {
			captureBytes += info.Size()
		} else {
			receiptBytes += info.Size()
		}
	}
	if mode == "off" {
		require.Zero(t, len(entries), "INCONCLUSIVE off mode wrote evidence")
	} else {
		for _, name := range []string{
			"stage-samples.ndjson", "parse-receipts.ndjson", "fr47-worker.ndjson", "fr47-pending-flush.ndjson",
			"holdout-raw-winners.ndjson.gz", "holdout-restored.ndjson.gz", "c5-source-cut.ndjson", "c5-rank.ndjson",
			"profile-ranks.ndjson", "profile-families.ndjson.gz", "product-complete.ndjson",
			"r51-cl-product-checked.ndjson.gz", "r51-cl-product-raw-admission.ndjson.gz",
			"r51-cl-product-post-isolation.ndjson.gz", "r51-cl-product-pre-framework-1.ndjson.gz",
			"r51-cl-product-post-restore.ndjson.gz", "r51-cl-product-published-file_graph.ndjson.gz",
			"r51-cl-product-published-relations.ndjson.gz", "r51-cl-product-published-contracts.ndjson.gz",
			"r51-cl-product-publication.ndjson.gz",
		} {
			require.True(t, seen[name], "INCONCLUSIVE required evidence stream missing or empty")
		}
	}
	marker = fmt.Sprintf(`R51_CALIBRATION {"arm":"product","mode":%q,"wall_ns":%d,"receipt_bytes":%d,"capture_bytes":%d}`,
		mode, wallNS, receiptBytes, captureBytes)
}
