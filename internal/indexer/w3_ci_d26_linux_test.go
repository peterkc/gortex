// R51 Run 1 supported D26 Product calibration. Only for a disposable Linux CI test tree.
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
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	w3CID26Commit        = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
	w3CID26Tree          = "80d872c9046d97633f2e2a2b380d7a2646b0eaaa"
	w3CID26ManifestSHA   = "68a6a518de43eb6c315fd06dccbc5ca5e0be2d5bf22f3cd4737ac7140f565022"
	w3CID26QueriesSHA    = "66c25de374996ceecb15827d235b200d3e92d36564689b1cd9a20da74c4a0f19"
	w3CID26Origin        = "https://github.com/peterkc/gortex.git"
)

//go:embed testdata/w3-ci-d26-supported-manifest.json
var w3CID26Manifest []byte

//go:embed testdata/w3-ci-d26-profile-queries.json
var w3CID26Queries []byte

func TestW3R51CalibrationProductSupportedOn1MiB(t *testing.T) {
	w3R51ProductCalibration(t, "on", "1048576")
}

func TestW3R51CalibrationProductSupportedOff1MiB(t *testing.T) {
	w3R51ProductCalibration(t, "off", "1048576")
}

func TestW3R51CalibrationProductSupportedOn1B(t *testing.T) {
	w3R51ProductCalibration(t, "on", "1")
}

func TestW3R51CalibrationProductSupportedOff1B(t *testing.T) {
	w3R51ProductCalibration(t, "off", "1")
}

// The small control runs before the measured producer in all four selectors.
func w3R51D26SupportedHoldoutControl(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		language string
		skip bool
		wantError string
	}{
		{name: "complete"},
		{name: "missing", path: ".gitignore", wantError: "effective language"},
		{name: "wrong-actual-language", path: ".gortex.yaml", language: "go", wantError: "effective language"},
		{name: "extra-held", path: "outside.json", language: "json", wantError: "unexpected held receipt"},
		{name: "same-basename", path: "foreign/package.json", language: "json", wantError: "unexpected held receipt"},
		{name: "alias", path: "bench/fixtures/di/angular/../angular/package.json", language: "json", wantError: "unexpected held receipt"},
		{name: "nonparse-was-parsed", path: "go.mod", language: "go", wantError: "nonparse support"},
		{name: "unapproved-held-skip", path: "outside.json", language: "json", skip: true, wantError: "unexpected held checked skip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := map[string]string{
				".gitignore": "gitignore",
				".gortex.yaml": "yaml",
				"bench/fixtures/di/angular/package.json": "json",
				"bench/fixtures/di/angular/tsconfig.json": "json",
				"bench/fixtures/di/nestjs/package.json": "json",
				"bench/fixtures/di/nestjs/tsconfig.json": "json",
				"main.go": "go",
			}
			var classifications map[string]rebuildClassificationFact
			switch {
			case tc.skip:
				classifications = map[string]rebuildClassificationFact{tc.path: {Language: tc.language, Size: 2, MaxFileSize: 1}}
			case tc.path == "":
			case tc.language == "":
				delete(paths, tc.path)
			default:
				paths[tc.path] = tc.language
			}
			err := w3CheckD26SupportedHoldout(classifications, &rebuildExtractorCensus{admitted: uint64(len(paths)), byPath: paths})
			if tc.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func w3R51ProductCalibration(t *testing.T, mode, spill string) {
	t.Helper()
	// The fork wrapper's conditional 5m diagnostic rerun must not start a producer.
	require.Equal(t, "1h30m0s", flag.Lookup("test.timeout").Value.String(), "INCONCLUSIVE: select the primary 90-minute job")
	require.Equal(t, "arm64", runtime.GOARCH, "INCONCLUSIVE: select the arm64 runner")
	if !t.Run("held-selection-control", w3R51D26SupportedHoldoutControl) {
		return
	}
	var marker, optionAMarker string
	t.Cleanup(func() {
		if !t.Failed() && marker != "" {
			if optionAMarker != "" {
				fmt.Println(optionAMarker)
			}
			fmt.Println(marker)
		}
	})
	deadline, ok := t.Deadline()
	require.True(t, ok, "INCONCLUSIVE missing test deadline")
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer cancel()
	tmp := t.TempDir()
	for _, name := range []string{"home", "config", "data", "state", "tmp", "cache", "checkout", "gortex-supported", "out"} {
		require.True(t, os.Mkdir(filepath.Join(tmp, name), 0o700) == nil, "INCONCLUSIVE create isolated state")
	}
	root, out := filepath.Join(tmp, "gortex-supported"), filepath.Join(tmp, "out")
	checkout := filepath.Join(tmp, "checkout")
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
		"W3_CORPUS": "gortex", "W3_SCOPE": "supported", "W3_NATIVE_PATH": "auto", "W3_PROFILE": "full",
		"W3_PROFILE_QUERIES": queries, "W3_SPILL_BYTES": spill,
		"W3_R51_CALIBRATION": mode, "W3_R51_CL": cl,
	} {
		t.Setenv(key, value)
	}
	optionAReceipt := filepath.Join(tmp, "option-a.ndjson")
	if spill == "1" {
		t.Setenv("W3_R51_OPTION_A", "1")
		t.Setenv(w3OptionAReceiptEnv, optionAReceipt)
		if !t.Run("option-a-receipt-control", w3OptionAReceiptControl) {
			return
		}
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = checkout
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
	require.Equal(t, "supported", m.Scope, "INCONCLUSIVE manifest scope")
	require.Len(t, m.Files, 7805, "INCONCLUSIVE manifest file count")
	// Match corpora.py: copy only the bound supported cohort into a new plain directory.
	// The fetched checkout is provenance only; neither its Git index nor excluded files enter W3_ROOT.
	for rel := range m.Files {
		require.NoError(t, ctx.Err(), "INCONCLUSIVE corpus setup deadline")
		from, to := filepath.Join(checkout, rel), filepath.Join(root, rel)
		info, err := os.Lstat(from)
		require.True(t, err == nil && info.Mode().IsRegular(), "INCONCLUSIVE source file type")
		data, err := os.ReadFile(from)
		require.True(t, err == nil, "INCONCLUSIVE read supported corpus file")
		require.True(t, os.MkdirAll(filepath.Dir(to), 0o700) == nil, "INCONCLUSIVE create supported corpus directory")
		require.True(t, os.WriteFile(to, data, 0o600) == nil, "INCONCLUSIVE write supported corpus file")
	}
	require.True(t, w3ProductCheckTree(ctx, root, m.Files) == nil, "INCONCLUSIVE corpus file inventory")
	require.True(t, os.RemoveAll(checkout) == nil, "INCONCLUSIVE discard provenance checkout")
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
	if spill == "1" {
		body, err := os.ReadFile(optionAReceipt)
		require.NoError(t, err, "STOP Option A: missing child receipt")
		var proof w3OptionAReceipt
		require.NoError(t, json.Unmarshal(body, &proof), "STOP Option A: invalid child receipt")
		require.NoError(t, w3OptionAValidate(proof))
		optionAMarker = fmt.Sprintf(`R51_OPTION_A {"mode":%q,"proof":%s}`,
			mode, strings.TrimSpace(string(body)))
	}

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
			"holdout-checked-receipts.ndjson", "raw-admission-holdout-scopes.ndjson",
			"post-isolation-holdout-scopes.ndjson", "before-restore-holdout-scopes.ndjson",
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

// A witness page and the same-sort receiver charge must cross strictly.
func w3OptionAReceiptControl(t *testing.T) {
	const threshold = store_pebble.W3OptionACandidateBytes
	const receiver = store_pebble.W3OptionAReceiverBytes
	t.Setenv("W3_PRODUCT_CHILD", "0")
	require.Equal(t, 1, store_pebble.W3OptionACandidateThreshold(1))
	require.Equal(t, 1, w3OptionAReceiverThreshold(1))
	t.Setenv("W3_PRODUCT_CHILD", "1")
	require.Equal(t, threshold, store_pebble.W3OptionACandidateThreshold(1))
	require.Equal(t, receiver, w3OptionAReceiverThreshold(1))
	require.Equal(t, receiver, store_pebble.W3OptionACandidateThreshold(receiver))
	require.Equal(t, receiver, w3OptionAReceiverThreshold(receiver))
	good := func() w3OptionAReceipt {
		c := store_pebble.W3OptionACandidateReceipt()
		c.Pages, c.PagesAboveThreshold = 2, 1
		c.MaxChargedPageBytes, c.MaxPageResultRows = threshold+1, 4
		c.LogicalRunUpperBoundAtMax = 3
		return w3OptionAReceipt{w3OptionAStageThresholds(1), c,
			w3OptionAReceiver{ThresholdBytes: receiver, ChargedBytes: receiver+1, MaxChargedBytes: receiver+1, SpillBytes: 17}}
	}
	require.NoError(t, w3OptionAValidate(good()))
	for _, tc := range []struct {
		name, want string
		mutate func(*w3OptionAReceipt)
	}{
		{"candidate-at-threshold", "missing V3 page crossing", func(r *w3OptionAReceipt) { r.Candidate.MaxChargedPageBytes = threshold }},
		{"no-witness-page", "missing V3 page crossing", func(r *w3OptionAReceipt) { r.Candidate.PagesAboveThreshold = 0 }},
		{"invented-page-spill", "invalid page bounds", func(r *w3OptionAReceipt) { r.Candidate.PhysicalSpillBytes = 1 }},
		{"wrong-page-bounds", "invalid page bounds", func(r *w3OptionAReceipt) { r.Candidate.MaxLogicalRuns++ }},
		{"receiver-at-threshold", "missing receiver threshold spill", func(r *w3OptionAReceipt) { r.Receiver.ChargedBytes = receiver }},
		{"unbound-receiver-charge", "missing receiver threshold spill", func(r *w3OptionAReceipt) { r.Receiver.MaxChargedBytes = receiver }},
		{"receiver-no-spill", "missing receiver threshold spill", func(r *w3OptionAReceipt) { r.Receiver.SpillBytes = 0 }},
		{"wrong-remaining-stage", "wrong threshold", func(r *w3OptionAReceipt) { r.StageThresholds["temporal"] = receiver }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := good()
			tc.mutate(&r)
			require.ErrorContains(t, w3OptionAValidate(r), tc.want)
		})
	}
}
