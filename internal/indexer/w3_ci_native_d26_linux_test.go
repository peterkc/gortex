// W3 diagnostic native D26 test, for a disposable Linux CI tree only.
package indexer

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

var w3CINativeD26DiskOK atomic.Bool

func init() { w3CINativeD26Observe = w3CINativeD26Disk }

func w3CINativeD26Disk(stage, event string) {
	if os.Getenv("W3_CI_NATIVE_D26_TEMP") == "" { return }
	for _, key := range []string{"W3_CI_NATIVE_D26_TEMP", "W3_CI_NATIVE_D26_REPO"} {
		var st syscall.Statfs_t
		if err := syscall.Statfs(os.Getenv(key), &st); err != nil {
			w3CINativeD26DiskOK.Store(false)
			fmt.Fprintf(os.Stderr, "W3_CI_NATIVE_D26 INCONCLUSIVE statfs stage=%q mount=%s error=%q\n", stage, key, err)
			continue
		}
		fmt.Fprintf(os.Stderr, "W3_CI_NATIVE_D26 disk stage=%q event=%s mount=%s free_bytes=%d free_inodes=%d\n", stage, event, key, uint64(st.Bavail)*uint64(st.Bsize), st.Ffree)
	}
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

func TestW3CINativeD26Direct(t *testing.T) {
	w3CINativeD26Run(t, "direct")
}

// Intentionally fail the same direct-route assertion with an observed shadow
// result. A setup/timeout/disk refusal is not a successful negative control.
func TestW3CINativeD26DirectRejectsShadow(t *testing.T) {
	w3CINativeD26Run(t, "shadow")
}

func w3CINativeD26Run(t *testing.T, mode string) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^"+t.Name()+"$" {
		t.Skip("native D26 pilot requires the exact standalone selector")
	}
	terminal := false
	defer func() {
		if !terminal { t.Error("W3_CI_NATIVE_D26 INCONCLUSIVE missing checked terminal route; see original failure") }
	}()
	repo, err := filepath.Abs("../..")
	require.NoError(t, err, "INCONCLUSIVE repository path")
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
		"W3_CORPUS": "gortex", "W3_SCOPE": "mixed", "W3_NATIVE_PATH": mode, "W3_PROFILE": "full",
		"W3_PROFILE_QUERIES": queries, "W3_SPILL_BYTES": "1048576",
		"W3_CI_NATIVE_D26_TEMP": tmp, "W3_CI_NATIVE_D26_REPO": repo,
	} { t.Setenv(key, value) }
	w3CINativeD26DiskOK.Store(true)
	w3CINativeD26Disk("setup", "entry")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		b, err := cmd.CombinedOutput()
		require.NoError(t, err, "INCONCLUSIVE corpus git %q: %s", args, b)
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
	fmt.Fprintf(os.Stderr, "W3_CI_NATIVE_D26 corpus verified commit=%s tree=%s files=%d manifest=%s\n", m.Commit, w3CINativeD26Tree, len(m.Files), w3CINativeD26ManifestSHA)
	w3CINativeD26Disk("setup", "exit")
	TestRebuildNativeLanguageProjection(t)
	require.NoError(t, w3CINativeD26TreeCheck(root, m.Files))
	b, err := os.ReadFile(filepath.Join(out, "native-receipt.json"))
	require.NoError(t, err)
	var receipt struct {
		Revision string `json:"revision"`
		Commit string `json:"commit"`
		Corpus string `json:"corpus"`
		Scope string `json:"scope"`
		RequestedPath string `json:"requested_path"`
		Shadow *bool `json:"shadow"`
		DrainedEdges *uint64 `json:"drained_edges"`
		AcceptedFiles int `json:"accepted_files"`
		Streams map[string]struct { SHA256 string `json:"sha256"`; Rows uint64 `json:"rows"` } `json:"streams"`
	}
	require.NoError(t, json.Unmarshal(b, &receipt))
	require.Equal(t, w3NativeRevision, receipt.Revision)
	require.Equal(t, m.Commit, receipt.Commit)
	require.Equal(t, m.Corpus, receipt.Corpus)
	require.Equal(t, m.Scope, receipt.Scope)
	require.Equal(t, mode, receipt.RequestedPath)
	require.NotNil(t, receipt.Shadow)
	require.NotNil(t, receipt.DrainedEdges)
	require.Positive(t, receipt.AcceptedFiles)
	for _, name := range []string{"accepted-inputs", "raw-admission", "native-raw-row-receipts", "native-raw-live", "after-main", "pre-framework-1", "post-frameworks", "post-external-calls", "publication"} {
		stream, ok := receipt.Streams[name]
		require.True(t, ok, "INCONCLUSIVE missing stream %s", name)
		require.Positive(t, stream.Rows, "INCONCLUSIVE empty stream %s", name)
		require.Len(t, stream.SHA256, 64, "INCONCLUSIVE stream digest %s", name)
	}
	w3CINativeD26Disk("native", "complete")
	require.True(t, w3CINativeD26DiskOK.Load(), "INCONCLUSIVE disk telemetry")
	fmt.Fprintf(os.Stderr, "W3_CI_NATIVE_D26 route requested=%s shadow=%t drained_edges=%d receipt_sha256=%x\n", mode, *receipt.Shadow, *receipt.DrainedEdges, sha256.Sum256(b))
	if *receipt.Shadow || *receipt.DrainedEdges != 0 {
		if mode == "shadow" && *receipt.Shadow && *receipt.DrainedEdges > 0 {
			terminal = true
			t.Fatal("W3_CI_NATIVE_D26 NEGATIVE_CONTROL_WRONG_ROUTE: observed shadow, not direct")
		}
		t.Fatal("INCONCLUSIVE native direct route was not observed")
	}
	require.Equal(t, "direct", mode, "INCONCLUSIVE shadow control did not select shadow")
	terminal = true
	t.Log("W3_CI_NATIVE_D26 DIRECT_COMPLETED (untimed pre-check only; no cross-tree parity or VM evidence)")
}
