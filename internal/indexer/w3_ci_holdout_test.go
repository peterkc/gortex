// CI-only entry points. The source fixtures and rank queries are copied from
// the frozen W3 packet. No operator-supplied environment or corpus is needed.
package indexer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func w3CIHoldout(t *testing.T, scope string, files map[string]string, run func(*testing.T)) {
	t.Helper()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "checkout")
	require.NoError(t, os.Mkdir(root, 0o700))
	var cleanGit []string
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "GIT_") {
			cleanGit = append(cleanGit, env)
		}
	}
	cleanGit = append(cleanGit,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_DATE=2026-11-27T00:00:00Z", "GIT_COMMITTER_DATE=2026-11-27T00:00:00Z",
	)
	git := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir, cmd.Env = root, cleanGit
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "--template=")
	hashes := make(map[string]string, len(files))
	for name, text := range files {
		by := []byte(text)
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, by, 0o600))
		hashes[name] = fmt.Sprintf("%x", sha256.Sum256(by))
	}
	git("add", "--", ".")
	git("-c", "user.name=W3 fixture", "-c", "user.email=w3-fixture@invalid.example",
		"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "commit", "-qm", "W3 holdout control")
	commit := git("rev-parse", "HEAD")
	manifest, err := json.Marshal(map[string]any{"commit":commit, "corpus":"gh-stack", "scope":scope, "files":hashes})
	require.NoError(t, err)
	manifestPath := filepath.Join(tmp, "manifest.json")
	require.NoError(t, os.WriteFile(manifestPath, manifest, 0o600))
	queries := filepath.Join(tmp, "queries.json")
	require.NoError(t, os.WriteFile(queries, []byte(w3CIHoldoutQueryBytes), 0o600))
	oldProcs := runtime.GOMAXPROCS(8)
	t.Cleanup(func() { runtime.GOMAXPROCS(oldProcs) })
	for key, val := range map[string]string{
		"GOMAXPROCS":"8", "GORTEX_PARSER_ISOLATION":"0",
		"W3_ROOT":root, "W3_MANIFEST":manifestPath, "W3_OUT":t.TempDir(),
		"W3_CORPUS":"gh-stack", "W3_SCOPE":scope, "W3_NATIVE_PATH":"auto", "W3_PROFILE":"full",
		"W3_PROFILE_QUERIES":queries, "W3_SPILL_BYTES":"1",
		"W3_PRODUCT_CHILD":"", "W3_HISTORY_PARSE_DIR":"", "W3_ARRIVAL":"", "W3_PROFILE_FORMAT_CONTROL":"",
	} {
		t.Setenv(key, val)
	}
	run(t)
}

const w3CIHoldoutQueryBytes = "[\n  {\n    \"id\": \"Q01\",\n    \"text\": \"the main function in cmd/gortex/main.go and show its command dispatch neighborhood.\",\n    \"repos\": [\n      \"gortex\"\n    ],\n    \"paths\": [],\n    \"limit\": 160\n  },\n  {\n    \"id\": \"Q02\",\n    \"text\": \"the main function in cmd/gortex/main.go and show its command dispatch neighborhood.\",\n    \"repos\": [\n      \"gortex\"\n    ],\n    \"paths\": [],\n    \"limit\": 160\n  },\n  {\n    \"id\": \"Q03\",\n    \"text\": \"main\",\n    \"repos\": [\n      \"gortex\"\n    ],\n    \"paths\": [\n      \"cmd/gortex/main.go\"\n    ],\n    \"limit\": 400\n  },\n  {\n    \"id\": \"common-ctx\",\n    \"text\": \"ctx\",\n    \"repos\": [],\n    \"paths\": [],\n    \"limit\": 50\n  },\n  {\n    \"id\": \"common-path\",\n    \"text\": \"path\",\n    \"repos\": [],\n    \"paths\": [],\n    \"limit\": 50\n  },\n  {\n    \"id\": \"bm25-ctx\",\n    \"text\": \"ctx ctx\",\n    \"repos\": [],\n    \"paths\": [],\n    \"limit\": 50\n  },\n  {\n    \"id\": \"bm25-path\",\n    \"text\": \"path path\",\n    \"repos\": [],\n    \"paths\": [],\n    \"limit\": 50\n  }\n]\n"

func TestW3CINativeHoldoutBuiltEmpty(t *testing.T) {
	w3CIHoldout(t, "supported", map[string]string{
		"z.go": "package p\nfunc AlphaValue() int { return 17 }\n",
	}, TestRebuildNativeLanguageProjection)
}

func TestW3CINativeHoldoutIsolatedControl(t *testing.T) {
	w3CIHoldout(t, "supported", map[string]string{
		"z.go": "package p\nimport \"os\"\nfunc Read() { _ = os.Getenv(\"SHARED\") }\n",
	}, TestRebuildNativeLanguageProjection)
}

func TestW3CINativeHoldoutMixedDeciding(t *testing.T) {
	w3CIHoldout(t, "mixed", map[string]string{
		"a.py": "import os\n\ndef env_only():\n    return os.getenv(\"HELD_ONLY\")\n\ndef shared():\n    return os.getenv(\"SHARED\")\n",
		"src/shop/__init__.py": "",
		"src/shop/pricing.py": "def apply_discount(price):\n    return price // 2\n",
		"tests/test_pricing.py": "from shop.pricing import apply_discount\n\ndef test_discount():\n    assert apply_discount(2) == 1\n",
		"z.go": "package p\nimport \"os\"\nfunc Read() { _ = os.Getenv(\"SHARED\") }\n",
	}, TestRebuildNativeLanguageProjection)
}
