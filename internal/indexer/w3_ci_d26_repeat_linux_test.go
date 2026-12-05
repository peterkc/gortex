// Disposable CI repeat witness. Never land on Product.
package indexer

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

const w3RepeatSchema = "gortex-d26-repeat/v2"
const w3RepeatLimit = 4 << 20

//go:embed testdata/w3-repeat/repeat-policy.json
var w3RepeatPolicy []byte

// Run only after Product and the unchanged D26 pilot receipt have completed.
// Seed the second inventory member before anything that can refuse. Even a
// hard kill of the subprocess leaves no extra path in the evidence directory.
func w3D26RepeatDigests(t *testing.T, streams, evidence string, deadline time.Time) {
	t.Helper()
	final := filepath.Join(evidence, "repeat-digests.json")
	invalid := []byte(`{"schema":"gortex-d26-repeat/v2","status":"INCOMPLETE"}` + "\n")
	require.NoError(t, w3RepeatReplace(final, invalid), "seed repeat refusal receipt")

	ref := os.Getenv("GITHUB_REF")
	var arm string
	switch ref {
	case "refs/heads/ci/storage/rep-a":
		arm = "A"
	case "refs/heads/ci/storage/rep-b":
		arm = "B"
	default:
		t.Fatal("repeat requires the reviewed A or B CI ref; pilot evidence retained")
	}
	id, err := strconv.ParseUint(os.Getenv("GITHUB_RUN_ID"), 10, 64)
	require.NoError(t, err, "invalid repeat run ID")
	require.Positive(t, id)
	attempt, err := strconv.ParseUint(os.Getenv("GITHUB_RUN_ATTEMPT"), 10, 64)
	require.NoError(t, err, "invalid repeat attempt")
	require.Positive(t, attempt)
	require.Equal(t, "test", os.Getenv("GITHUB_JOB"))
	packet, err := filepath.Abs("testdata/w3-repeat")
	require.NoError(t, err)
	anchors, err := os.ReadFile("testdata/w3-mini/anchors.json")
	require.NoError(t, err)
	var pin struct {
		OverlayTree string `json:"overlay_tree"`
	}
	require.NoError(t, json.Unmarshal(anchors, &pin))
	require.Len(t, pin.OverlayTree, 40)
	selector, err := os.ReadFile("../../.github/fork-test.txt")
	require.NoError(t, err)
	link, err := w3ProductLink()
	require.NoError(t, err)
	binding := map[string]any{
		"arm": arm,
		"identity": map[string]any{
			"tree": pin.OverlayTree, "corpus_commit": w3D26PilotCommit,
			"fixture_sha256":  w3D26PilotManifestSHA,
			"policy_sha256":   fmt.Sprintf("%x", sha256.Sum256(w3RepeatPolicy)),
			"selector_sha256": fmt.Sprintf("%x", sha256.Sum256(selector)),
			"observer":        "ON", "spill_bytes": link.SpillBytes,
			"fallback_budget_bytes": rebuildfallbackaudit.DefaultExactBudgetBytes,
		},
		"run": map[string]any{"id": id, "attempt": attempt, "job": "test", "ref": ref},
	}
	input, err := json.Marshal(binding)
	require.NoError(t, err)
	work := t.TempDir()
	identity := filepath.Join(work, "identity.json")
	require.NoError(t, os.WriteFile(identity, input, 0o600))

	// A valid seed names every unmeasured stream. It survives an interpreter
	// refusal, unknown policy bytes, SIGKILL, or a partial scratch write.
	var policy struct{ Streams map[string]json.RawMessage }
	require.NoError(t, json.Unmarshal(w3RepeatPolicy, &policy))
	require.Len(t, policy.Streams, 96)
	pending := make([]string, 0, len(policy.Streams))
	raw := make(map[string]any, len(policy.Streams))
	rows := make(map[string]any, len(policy.Streams))
	for name := range policy.Streams {
		pending = append(pending, name)
		raw[name] = map[string]any{"status": "INCOMPLETE"}
		rows[name] = map[string]any{"status": "INCOMPLETE", "groups": map[string]any{}, "keys": map[string]any{}}
	}
	slices.Sort(pending)
	binding["schema"], binding["status"] = w3RepeatSchema, "INCOMPLETE"
	binding["pending"], binding["raw"], binding["streams"] = pending, raw, rows
	seed, err := json.Marshal(binding)
	require.NoError(t, err)
	require.NoError(t, w3RepeatReplace(final, seed), "publish repeat seed")

	// Leave five minutes for workflow staging. SIGTERM comes before a bounded
	// SIGKILL. The subprocess writes only to the private work directory.
	stop := deadline.Add(-5 * time.Minute)
	seconds := max(0, min(1500, int(time.Until(stop)/time.Second)-15))
	if seconds == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(seconds+5)*time.Second)
	defer cancel()
	output := filepath.Join(work, "repeat-digests.json")
	checkpoint := filepath.Join(work, "checkpoint.json")
	cmd := exec.CommandContext(ctx, "/usr/bin/python3", "-I", "-B", filepath.Join(packet, "repeat_projector.py"),
		"--streams", streams, "--policy", filepath.Join(packet, "repeat-policy.json"),
		"--pair-spec", filepath.Join(packet, "pair-spec.json"), "--accepted", filepath.Join(packet, "accepted.json"),
		"--identity", identity, "--output", output, "--checkpoint", checkpoint, "--seconds", strconv.Itoa(seconds))
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	for _, path := range []string{output, checkpoint} {
		r, err := w3RepeatRead(path)
		if err == nil {
			require.NoError(t, w3RepeatReplace(final, r), "publish repeat receipt")
			return
		}
	}
	// Never log subprocess text, raw rows or paths from its inputs.
	if runErr != nil {
		t.Log("repeat projector did not finish; all-pending evidence retained")
	}
}

func w3RepeatRead(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > w3RepeatLimit {
		return nil, fmt.Errorf("invalid repeat file")
	}
	b, err := io.ReadAll(io.LimitReader(f, w3RepeatLimit+1))
	if err != nil || len(b) > w3RepeatLimit || int64(len(b)) != info.Size() {
		return nil, fmt.Errorf("invalid repeat file length")
	}
	var receipt struct{ Schema, Status string }
	if err := json.Unmarshal(b, &receipt); err != nil || receipt.Schema != w3RepeatSchema || (receipt.Status != "INCOMPLETE" && receipt.Status != "COMPLETE") {
		return nil, fmt.Errorf("invalid repeat receipt")
	}
	return b, nil
}

// Stage next to, not inside, the evidence directory. Only the final rename
// changes its exact two-member inventory.
func w3RepeatReplace(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(filepath.Dir(path)), ".repeat-digests-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(b)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
