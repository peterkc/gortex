// W3 D26 mixed PRODUCT pre-check, only for a disposable Linux CI test tree.
package indexer

import (
	"bufio"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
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
	w3CID26Commit = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
	w3CID26Tree = "80d872c9046d97633f2e2a2b380d7a2646b0eaaa"
	w3CID26ManifestSHA = "efaf8d6819db21a98ce08b19c49326cd0212e96000426d616310d9697a09b83b"
	w3CID26QueriesSHA = "66c25de374996ceecb15827d235b200d3e92d36564689b1cd9a20da74c4a0f19"
	w3CID26Origin = "https://github.com/peterkc/gortex.git"
)

//go:embed testdata/w3-ci-d26-mixed-manifest.json
var w3CID26Manifest []byte

//go:embed testdata/w3-ci-d26-profile-queries.json
var w3CID26Queries []byte

type w3CID26Failure struct {
	Stage string `json:"stage"`
	Kind string `json:"kind"`
	Class string `json:"class"`
	Detail string `json:"detail"`
}

var (
	w3CID26OwnerSeen bool
	w3CID26OwnerErr error
)

func init() {
	w3CID26Observe = w3CID26LogStage
}

// Classify only typed worker causes. The transport preserves the registered
// sentinel but not the original errno; recognize its exact Linux text too.
// Unknown or transport-only failures are not diagnostic product results.
func w3CID26FailureOf(stage string, err error) w3CID26Failure {
	f := w3CID26Failure{Stage: stage, Class: "INCONCLUSIVE", Detail: err.Error()}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) ||
		errors.Is(err, ErrBuildInputChanged) || errors.Is(err, errRebuildBuildWire) ||
		errors.Is(err, errRebuildBuildIncomplete) {
		return f
	}
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT, syscall.EIO, syscall.EROFS, syscall.EMFILE,
		syscall.ENFILE, os.ErrPermission, context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, cause) || strings.Contains(f.Detail, cause.Error()) {
			return f
		}
	}
	for _, kind := range rebuildFailureKinds[1:] {
		if kind != nil && errors.Is(err, kind) {
			f.Kind = kind.Error()
			f.Class = "TYPED_REFUSAL"
			// Same precedence as buildRefusal: a view can wrap a more
			// specific stage cause, which the worker sends instead.
			if kind != store_pebble.ErrRebuildView {
				break
			}
		}
	}
	return f
}

func w3CID26SaveFailure(f w3CID26Failure) {
	fmt.Fprintf(os.Stderr, "W3_CI_D26 failure class=%s stage=%q kind=%q error=%q\n", f.Class, f.Stage, f.Kind, f.Detail)
	// Do not alter the product's error or stage result if telemetry fails.
	file, err := os.OpenFile(os.Getenv("W3_CI_D26_FAILURES"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		err = errors.Join(json.NewEncoder(file).Encode(f), file.Close())
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "W3_CI_D26 INCONCLUSIVE failure receipt unavailable: %q\n", err)
	}
}

func w3CID26LogStage(tag, event string, stageErr error) {
	if os.Getenv("W3_CI_D26_FAILURES") == "" {
		return
	}
	if tag == "owner" {
		w3CID26OwnerSeen = true
		w3CID26OwnerErr = stageErr
	}
	// Child stdout is the wire protocol. Only stderr is diagnostic.
	for _, key := range []string{"W3_CI_D26_TEMP", "W3_CI_D26_REPO"} {
		path := os.Getenv(key)
		var st syscall.Statfs_t
		if err := syscall.Statfs(path, &st); err != nil {
			w3CID26SaveFailure(w3CID26Failure{Stage: tag, Class: "INCONCLUSIVE", Detail: fmt.Sprintf("statfs %s: %v", key, err)})
			continue
		}
		fmt.Fprintf(os.Stderr, "W3_CI_D26 disk stage=%q event=%s mount=%s pid=%d free_bytes=%d free_inodes=%d\n",
			tag, event, key, os.Getpid(), uint64(st.Bavail)*uint64(st.Bsize), st.Ffree)
	}
	if stageErr != nil {
		w3CID26SaveFailure(w3CID26FailureOf(tag, stageErr))
	}
}

func w3CID26Result(t *testing.T, failurePath string) {
	file, err := os.Open(failurePath)
	if err != nil {
		t.Errorf("W3_CI_D26 INCONCLUSIVE missing failure telemetry: %v", err)
		return
	}
	defer file.Close()
	var child []w3CID26Failure
	var inconclusive bool
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		var f w3CID26Failure
		if err := json.Unmarshal(scan.Bytes(), &f); err != nil {
			t.Errorf("W3_CI_D26 INCONCLUSIVE invalid failure telemetry: %v", err)
			return
		}
		inconclusive = inconclusive || f.Class != "TYPED_REFUSAL"
		if f.Stage != "owner" {
			child = append(child, f)
		}
	}
	if err := scan.Err(); err != nil {
		t.Errorf("W3_CI_D26 INCONCLUSIVE read failure telemetry: %v", err)
		return
	}
	if !t.Failed() && w3CID26OwnerSeen && w3CID26OwnerErr == nil && !inconclusive && len(child) == 0 {
		t.Log("W3_CI_D26 PRODUCT_COMPLETED (refusal pre-check only; no parity or resource proof)")
		return
	}
	if !inconclusive && w3CID26OwnerErr != nil && errors.Is(w3CID26OwnerErr, ErrRebuildWorker) {
		owner := w3CID26FailureOf("owner", w3CID26OwnerErr)
		for _, f := range child {
			if owner.Class == "TYPED_REFUSAL" && f.Class == owner.Class && f.Kind == owner.Kind {
				t.Logf("W3_CI_D26 PRODUCT_REFUSAL stage=%q kind=%q error=%q owner=%q", f.Stage, f.Kind, f.Detail, owner.Detail)
				return // keep the original assertion failure
			}
		}
	}
	t.Error("W3_CI_D26 INCONCLUSIVE setup, timeout, capacity, telemetry, or unbound refusal; see original test error")
}

func TestW3CIProductD26Mixed(t *testing.T) {
	// The test job checks out a shallow prepared H. Do not depend on its
	// history or modify its .git. Fetch only the fixed public corpus into
	// a separate repository (a real .git directory, not a linked worktree).
	repo, err := filepath.Abs("../..")
	require.NoError(t, err, "INCONCLUSIVE repository path")
	tmp := t.TempDir()
	failurePath := filepath.Join(tmp, "failures.ndjson")
	require.NoError(t, os.WriteFile(failurePath, nil, 0o600), "INCONCLUSIVE failure receipt")
	w3CID26OwnerSeen, w3CID26OwnerErr = false, nil
	defer w3CID26Result(t, failurePath)
	deadline, ok := t.Deadline()
	require.True(t, ok, "INCONCLUSIVE missing test deadline")
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer cancel()
	warning := time.AfterFunc(time.Until(deadline.Add(-5*time.Second)), func() {
		fmt.Fprintln(os.Stderr, "W3_CI_D26 INCONCLUSIVE test deadline imminent; no product completion receipt")
	})
	defer warning.Stop()

	for _, name := range []string{"home", "config", "data", "state", "tmp", "cache", "gortex", "out"} {
		require.NoError(t, os.Mkdir(filepath.Join(tmp, name), 0o700), "INCONCLUSIVE create isolated state")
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
		"W3_CI_D26_TEMP": tmp, "W3_CI_D26_REPO": repo, "W3_CI_D26_FAILURES": failurePath,
	} {
		t.Setenv(key, value)
	}
	w3CID26LogStage("setup", "entry", nil)

	// Reject classifier drift before the expensive build. These are controls
	// for the diagnostic label, not for the product's error semantics.
	kind := store_pebble.ErrRebuildUnknownProvenance
	require.Equal(t, kind.Error(), w3CID26FailureOf("control", errors.Join(ErrRebuildWorker, kind)).Kind, "INCONCLUSIVE classifier control")
	for _, failure := range []error{errors.Join(kind, syscall.ENOSPC), errors.Join(kind, context.DeadlineExceeded),
		fmt.Errorf("%w: %s", kind, syscall.ENOSPC.Error()), ErrRebuildWorker} {
		require.Equal(t, "INCONCLUSIVE", w3CID26FailureOf("control", failure).Class, "INCONCLUSIVE classifier control")
	}

	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		b, err := cmd.CombinedOutput()
		require.NoError(t, err, "INCONCLUSIVE corpus git %q: %s", args, b)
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
	require.NoError(t, w3ProductCheckTree(ctx, root, m.Files), "INCONCLUSIVE corpus file inventory")
	require.NoError(t, os.WriteFile(manifest, w3CID26Manifest, 0o600), "INCONCLUSIVE write manifest")
	require.NoError(t, os.WriteFile(queries, w3CID26Queries, 0o600), "INCONCLUSIVE write queries")
	fmt.Fprintf(os.Stderr, "W3_CI_D26 corpus verified commit=%s tree=%s files=%d manifest=%s\n", m.Commit, w3CID26Tree, len(m.Files), w3CID26ManifestSHA)
	w3CID26LogStage("setup", "exit", nil)
	TestW3ProductProjection(t)
}
