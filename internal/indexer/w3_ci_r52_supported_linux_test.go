// R52 disposable fork CI: exact D26 supported Product through Relations.
package indexer

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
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
	w3R52CICommit = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
	w3R52CITree = "80d872c9046d97633f2e2a2b380d7a2646b0eaaa"
	w3R52CIManifestSHA = "68a6a518de43eb6c315fd06dccbc5ca5e0be2d5bf22f3cd4737ac7140f565022"
)

//go:embed testdata/w3-ci-r52-supported-manifest.json
var w3R52CIManifest []byte

func TestW3CIProductD26SupportedClosure(t *testing.T) {
	deadline, ok := t.Deadline()
	require.True(t, ok, "CI requires a test deadline")
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer cancel()
	tmp := t.TempDir()
	for _, dir := range []string{"home", "config", "data", "state", "tmp", "cache", "fetched", "supported", "out"} {
		require.NoError(t, os.Mkdir(filepath.Join(tmp, dir), 0o700))
	}
	fetched, root, out := filepath.Join(tmp, "fetched"), filepath.Join(tmp, "supported"), filepath.Join(tmp, "out")
	manifest := filepath.Join(tmp, "manifest.json")
	for _, entry := range os.Environ() {
		key, old, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "GORTEX_") || strings.HasPrefix(key, "W3_") {
			require.NoError(t, os.Unsetenv(key))
			t.Cleanup(func() { _ = os.Setenv(key, old) })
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
		"W3_CORPUS": "gortex", "W3_SCOPE": "supported", "W3_NATIVE_PATH": "auto", "W3_PROFILE": "full",
		"W3_SPILL_BYTES": "1048576", "W3_R52_ATTRIBUTION": "1",
	} {
		t.Setenv(key, value)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = fetched
		b, err := cmd.CombinedOutput()
		require.NoError(t, err, "public D26 corpus git %q: %s", args, b)
		return strings.TrimSpace(string(b))
	}
	git("init", "-q", "--template=")
	git("fetch", "--no-tags", "--depth=1", "https://github.com/peterkc/gortex.git", w3R52CICommit)
	require.Equal(t, w3R52CICommit, git("rev-parse", "FETCH_HEAD"))
	git("-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", w3R52CICommit)
	require.Equal(t, w3R52CITree, git("rev-parse", "HEAD^{tree}"))
	require.Equal(t, w3R52CIManifestSHA, fmt.Sprintf("%x", sha256.Sum256(w3R52CIManifest)))
	var m w3ProductManifest
	require.NoError(t, json.Unmarshal(w3R52CIManifest, &m))
	require.Equal(t, w3R52CICommit, m.Commit)
	require.Equal(t, "gortex", m.Corpus)
	require.Equal(t, "supported", m.Scope)
	require.Len(t, m.Files, 7805)
	for rel, want := range m.Files {
		require.NoError(t, ctx.Err())
		require.True(t, fs.ValidPath(rel) && rel != ".")
		src, dst := filepath.Join(fetched, rel), filepath.Join(root, rel)
		info, err := os.Lstat(src)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular(), "source must be regular: %s", rel)
		data, err := os.ReadFile(src)
		require.NoError(t, err)
		require.Equal(t, want, fmt.Sprintf("%x", sha256.Sum256(data)), "D26 source: %s", rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o700))
		require.NoError(t, os.WriteFile(dst, data, 0o600))
	}
	require.NoError(t, os.WriteFile(manifest, w3R52CIManifest, 0o600))
	fmt.Fprintf(os.Stderr, "R52_CI_SCOPE commit=%s tree=%s files=%d manifest=%s\n", m.Commit, w3R52CITree, len(m.Files), w3R52CIManifestSHA)
	TestW3ProductProjection(t)
}
