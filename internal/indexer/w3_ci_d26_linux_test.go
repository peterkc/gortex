// Disposable Linux CI adapter. Never land on Product.
package indexer

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	w3D26PilotCommit = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
	w3D26PilotTree = "80d872c9046d97633f2e2a2b380d7a2646b0eaaa"
	w3D26PilotManifestSHA = "efaf8d6819db21a98ce08b19c49326cd0212e96000426d616310d9697a09b83b"
	w3D26PilotQueriesSHA = "66c25de374996ceecb15827d235b200d3e92d36564689b1cd9a20da74c4a0f19"
	w3D26PilotToggleSHA = "1817989af11c81f752ff32ed4471b1eb24e9660b8798b74d2c9799fb461e9ce3"
)

//go:embed testdata/w3-ci-d26-mixed-manifest.json
var w3D26PilotManifest []byte

//go:embed testdata/w3-ci-d26-profile-queries.json
var w3D26PilotQueries []byte

//go:embed testdata/w3-ci-d26-pilot-toggle.json
var w3D26PilotToggle []byte

func TestW3CIProductD26Mixed(t *testing.T) {
	started := time.Now()
	require.Equal(t, "arm64", runtime.GOARCH)
	evidence := os.Getenv("GORTEX_CI_EVIDENCE_DIR")
	require.True(t, filepath.IsAbs(evidence) && filepath.Clean(evidence) == evidence, "pilot requires fork-test evidence")
	info, err := os.Lstat(evidence)
	require.NoError(t, err)
	require.True(t, info.IsDir(), "evidence must be a real directory")
	entries, err := os.ReadDir(evidence)
	require.NoError(t, err)
	require.Empty(t, entries, "evidence directory must start empty")
	deadline, ok := t.Deadline()
	require.True(t, ok, "pilot requires a test deadline")
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer cancel()
	warning := time.AfterFunc(time.Until(deadline.Add(-5*time.Second)), func() {
		fmt.Fprintln(os.Stderr, "W3_D26_PILOT deadline imminent; require a terminal artifact or treat as INCONCLUSIVE")
	})
	defer warning.Stop()

	tmp := t.TempDir()
	root := filepath.Join(tmp, "gortex")
	arm := filepath.Join(tmp, "PRODUCT-owner")
	streams := filepath.Join(arm, "streams")
	fallback := filepath.Join(arm, "fallback")
	preflight := filepath.Join(tmp, "preflight")
	manifest, queries, toggle := filepath.Join(tmp, "manifest.json"), filepath.Join(tmp, "queries.json"), filepath.Join(tmp, "toggle.json")
	for _, dir := range []string{"home", "config", "data", "state", "cache", "tmp", "gortex", "PRODUCT-owner", "PRODUCT-owner/streams", "PRODUCT-owner/fallback", "preflight"} {
		require.NoError(t, os.Mkdir(filepath.Join(tmp, dir), 0o700))
	}
	// Copy H1's environment isolation. Read the evidence path before clearing
	// inherited GORTEX_*; the Product subprocess must not write CI evidence.
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "GORTEX_") || strings.HasPrefix(key, "W3_") {
			require.NoError(t, os.Unsetenv(key))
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
		"GORTEX_PARSER_ISOLATION": "0", "W3_ROOT": root, "W3_OUT": streams, "W3_MANIFEST": manifest,
		"W3_CORPUS": "gortex", "W3_SCOPE": "mixed", "W3_PROFILE": "full", "W3_PROFILE_QUERIES": queries, "W3_SPILL_BYTES": "1048576",
	} {
		t.Setenv(key, value)
	}

	for _, pin := range []struct {
		path, sha string
		raw       []byte
	}{
		{manifest, w3D26PilotManifestSHA, w3D26PilotManifest},
		{queries, w3D26PilotQueriesSHA, w3D26PilotQueries},
		{toggle, w3D26PilotToggleSHA, w3D26PilotToggle},
	} {
		require.Equal(t, pin.sha, fmt.Sprintf("%x", sha256.Sum256(pin.raw)), "embedded input SHA mismatch")
		require.NoError(t, os.WriteFile(pin.path, pin.raw, 0o600))
	}
	var m w3ProductManifest
	require.NoError(t, json.Unmarshal(w3D26PilotManifest, &m))
	require.Equal(t, w3D26PilotCommit, m.Commit)
	require.Equal(t, "gortex", m.Corpus)
	require.Equal(t, "mixed", m.Scope)
	require.Len(t, m.Files, 8117)

	w3D26PilotResources(t, ctx, "before-fetch", started, root, streams, evidence)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		b, err := cmd.CombinedOutput()
		require.NoError(t, err, "INCONCLUSIVE corpus git %q: %s", args, b)
		return strings.TrimSpace(string(b))
	}
	git("init", "-q", "--template=")
	git("remote", "add", "origin", "https://github.com/peterkc/gortex.git")
	git("fetch", "--no-tags", "--depth=1", "origin", w3D26PilotCommit)
	require.Equal(t, w3D26PilotCommit, git("rev-parse", "FETCH_HEAD"))
	git("-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", w3D26PilotCommit)
	require.Equal(t, w3D26PilotCommit, git("rev-parse", "HEAD"))
	require.Equal(t, w3D26PilotTree, git("rev-parse", "HEAD^{tree}"))
	require.Equal(t, w3D26PilotTree, git("write-tree"))
	gitDir, err := os.Lstat(filepath.Join(root, ".git"))
	require.NoError(t, err)
	require.True(t, gitDir.IsDir(), "checkout requires a real .git directory")
	require.NoError(t, w3ProductCheckTree(ctx, root, m.Files))
	t.Logf("W3_D26_PILOT corpus verified commit=%s tree=%s files=%d manifest_sha256=%s", m.Commit, w3D26PilotTree, len(m.Files), w3D26PilotManifestSHA)

	w3D26PilotResources(t, ctx, "before-recipe-preflight", started, root, streams, evidence)
	// The owner otherwise logs a toggle admission error but keeps building.
	// Check the stable embedded W1 recipe pin before spending the long arm.
	if !t.Run("recipe-only", func(t *testing.T) {
		t.Setenv("W3_OUT", preflight)
		t.Setenv("W3_MINI_RECIPE_ONLY", "1")
		TestW3ProductProjection(t)
	}) {
		t.Fatal("INCONCLUSIVE recipe-only preflight failed")
	}
	var proposal w3FallbackToggle
	require.NoError(t, json.Unmarshal(w3D26PilotToggle, &proposal))
	recipe, err := os.ReadFile(filepath.Join(preflight, "product-input.ndjson"))
	require.NoError(t, err)
	var input struct {
		Request struct {
			Witness struct {
				Recipe [32]byte
			}
		}
	}
	require.NoError(t, json.Unmarshal(recipe, &input))
	recipeBytes, err := json.Marshal(input.Request.Witness.Recipe)
	require.NoError(t, err)
	require.Equal(t, proposal.RecipeSHA256, fmt.Sprintf("%x", sha256.Sum256(recipeBytes)), "INCONCLUSIVE: hosted recipe differs from W1")
	t.Setenv("W3_FALLBACK_TOGGLE", toggle)
	t.Setenv("W3_FALLBACK_SHA256", w3D26PilotToggleSHA)
	t.Setenv("W3_FALLBACK_DIR", fallback)
	audit, err := w3ReadFallbackToggle()
	require.NoError(t, err)
	require.NotNil(t, audit)
	require.Equal(t, 1<<30, int(audit.toggle.BudgetBytes), "pilot requires the explicitly bound measuring ceiling")
	w3D26PilotResources(t, ctx, "before-product", started, root, streams, evidence)
	productOK := t.Run("observer-on", TestW3ProductProjection)
	w3D26PilotResources(t, ctx, "after-product", started, root, streams, evidence)
	if !productOK {
		t.Fatal("INCONCLUSIVE Product did not complete; no terminal artifact")
	}
	w3D26PilotResources(t, ctx, "before-evidence", started, root, streams, evidence)
	require.NoError(t, w3D26PilotPack(evidence, arm, w3D26PilotToggleSHA), "INCONCLUSIVE no accepted terminal artifact")
	w3D26PilotResources(t, ctx, "after-evidence", started, root, streams, evidence)
}

// These are stage samples, not peak usage. Use the runner log for custody.
func w3D26PilotResources(t *testing.T, ctx context.Context, stage string, started time.Time, paths ...string) {
	t.Helper()
	t.Logf("W3_D26_PILOT stage=%s elapsed=%s", stage, time.Since(started).Round(time.Millisecond))
	nproc, err := exec.CommandContext(ctx, "nproc").CombinedOutput()
	if err != nil {
		t.Logf("W3_D26_PILOT nproc unavailable: %v", err)
	} else {
		t.Logf("W3_D26_PILOT nproc=%s", strings.TrimSpace(string(nproc)))
	}
	mem, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		t.Logf("W3_D26_PILOT /proc/meminfo unavailable: %v", err)
	} else {
		for _, line := range strings.Split(string(mem), "\n") {
			if strings.HasPrefix(line, "MemTotal:") || strings.HasPrefix(line, "MemAvailable:") || strings.HasPrefix(line, "SwapTotal:") {
				t.Logf("W3_D26_PILOT /proc/meminfo %s", line)
			}
		}
	}
	disk, err := exec.CommandContext(ctx, "df", append([]string{"-B1", "-P", "--", "."}, paths...)...).CombinedOutput()
	if err != nil {
		t.Logf("W3_D26_PILOT df unavailable: %v", err)
	} else {
		t.Logf("W3_D26_PILOT df bytes:\n%s", strings.TrimSpace(string(disk)))
	}
}
