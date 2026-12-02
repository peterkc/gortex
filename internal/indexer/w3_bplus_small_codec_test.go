// Disposable B+ small-fixture handoff. No D26/corpus or VM evidence credit.
package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Mirror the descriptor of store_pebble.TestW3BPlusSelectedTypedCodecReceipt.
type w3BPlusSmallCodecInput struct {
	Path string `json:"path"`
	SHA  string `json:"sha256"`
	Size int64  `json:"size"`
}

type w3BPlusSmallCodecSpec struct {
	Scope    string                 `json:"scope"`
	Arm      string                 `json:"arm"`
	Spill    int                    `json:"spill"`
	Cut      string                 `json:"cut"`
	Native   w3BPlusSmallCodecInput `json:"native_selected"`
	Typed    w3BPlusSmallCodecInput `json:"native_typed"`
	Physical w3BPlusSmallCodecInput `json:"physical"`
}

const w3BPlusSmallCodecTest = "TestW3BPlusSelectedTypedCodecReceipt"

var w3BPlusSmallCodecVerdict = regexp.MustCompile(`(?m)^--- (PASS|FAIL): ` + w3BPlusSmallCodecTest + ` \([0-9]+\.[0-9]+s\)$`)

func w3BPlusSmallProductCodec(t *testing.T, armDir, nativeDir string, spill int) {
	t.Helper()
	arm := filepath.Base(armDir)
	require.True(t, arm == "PRODUCT" && spill == 1<<20 || arm == "PRODUCT-1" && spill == 1, "wrong codec arm/spill: %q/%d", arm, spill)
	require.True(t, filepath.IsAbs(armDir) && filepath.IsAbs(nativeDir), "codec receipt directories must be absolute")
	resolved, err := filepath.EvalSymlinks(armDir)
	require.NoError(t, err)
	require.Equal(t, armDir, resolved, "aliased codec output directory")
	require.Equal(t, "ORACLE-D72-SELECTED", filepath.Base(nativeDir))

	// Native CI 46919951403, manifest 61cb1e1363b8e6b2fadfa9a938c43217cf4cd878b028e8f9c008d91f5ea20555.
	// The actual codec independently verifies these seals on every positive cut.
	spec := w3BPlusSmallCodecSpec{
		Scope: "mixed",
		Arm:   arm,
		Spill: spill,
		Native: w3BPlusSmallCodecInput{
			Path: filepath.Join(nativeDir, "native-contracts-before-write.ndjson"),
			SHA:  "cd8054d1208db9c42f8f29e628f064a996de65de5010f338f3409ee51cd00788",
			Size: 867,
		},
		Typed: w3BPlusSmallCodecInput{
			Path: filepath.Join(nativeDir, "native-k3-typed.ndjson"),
			SHA:  "7b2a741a4a0b823b75a3ce9b6dad5c1195014dbefa81a9bfdd97fc2a01894722",
			Size: 828,
		},
	}

	// Compile once for this arm. Keep the executable outside the receipt tree.
	binary := filepath.Join(t.TempDir(), "selected-codec.test")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-mod=readonly", "-p=2", "-o", binary, "./internal/graph/store_pebble")
	cmd.Dir = "../.." // go test starts the caller in internal/indexer.
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "compile selected codec: %s", output)

	// The pinned native fixture elects one N and one E. Physical counts are
	// N/F/R in private, none at relations, then 1 N + 57 N indexes + 5 E rows.
	cuts := []struct {
		name string
		rows int
	}{
		{"pre-framework-1", 3},
		{"post-frameworks", 3},
		{"post-external-calls", 3},
		{"published-relations", 0},
		{"published-contracts", 63},
		{"publication", 63},
	}
	counts := make(map[string]json.RawMessage, len(cuts))
	for _, cut := range cuts {
		spec.Cut = cut.name
		spec.Physical = w3BPlusSmallPhysicalInput(t, filepath.Join(armDir, cut.name+"-physical.ndjson.gz"))
		exit, markers, log := w3BPlusSmallRunCodec(t, binary, armDir, cut.name, spec)
		require.Zero(t, exit, "%s: %s", cut.name, log)
		require.Equal(t, "PASS", w3BPlusSmallLogVerdict(t, cut.name, log))
		want := fmt.Sprintf(`{"physical_rows":%d,"selected_edges":1,"selected_nodes":1}`, cut.rows)
		require.Equal(t, []string{want}, markers, "%s: %s", cut.name, log)
		counts[cut.name] = json.RawMessage(markers[0])
	}

	// Keep publication's exact input paths, hashes and sizes. Change only the
	// declared cut, to another valid cut. Do not alter or replace raw evidence.
	spec.Cut = "published-contracts"
	exit, markers, log := w3BPlusSmallRunCodec(t, binary, armDir, "wrong-cut", spec)
	require.Equal(t, 1, exit, "%s", log)
	require.Equal(t, "FAIL", w3BPlusSmallLogVerdict(t, "wrong-cut", log))
	require.Empty(t, markers, "%s", log)
	require.Regexp(t, `(?m)^[\t ]*foreign mixed physical path[\t ]*$`, log)
	w3BPlusSmallCodecJSON(t, filepath.Join(armDir, "fixture-codec-summary.result.json"), map[string]any{
		"arm": arm, "spill": spill, "cuts": counts, "wrong_cut_exit": exit,
	})
}

func w3BPlusSmallPhysicalInput(t *testing.T, path string) w3BPlusSmallCodecInput {
	t.Helper()
	const limit = 1 << 20
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	st, err := f.Stat()
	require.NoError(t, err)
	require.True(t, st.Mode().IsRegular() && st.Size() > 0 && st.Size() <= limit, "invalid fixture physical input: %s", path)
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	require.NoError(t, err)
	require.Equal(t, st.Size(), n, "physical size changed: %s", path)
	return w3BPlusSmallCodecInput{Path: path, SHA: fmt.Sprintf("%x", h.Sum(nil)), Size: n}
}

func w3BPlusSmallRunCodec(t *testing.T, binary, armDir, label string, spec w3BPlusSmallCodecSpec) (int, []string, string) {
	t.Helper()
	base := filepath.Join(armDir, "fixture-codec-"+label)
	path := base + ".spec.json"
	w3BPlusSmallCodecJSON(t, path, spec)
	cmd := exec.CommandContext(t.Context(), binary, "-test.v", "-test.run=^"+w3BPlusSmallCodecTest+"$", "-test.timeout=30s", "-w3-bplus-selected-spec="+path)
	out, err := cmd.CombinedOutput()
	require.LessOrEqual(t, len(out), 8<<10, "oversized codec log: %s", label)
	require.NoError(t, os.WriteFile(base+".stdout.log", out, 0600))
	require.NotNil(t, cmd.ProcessState, "%s did not run: %v", label, err)
	exit := cmd.ProcessState.ExitCode()
	require.NoError(t, os.WriteFile(base+".exit.txt", []byte(strconv.Itoa(exit)+"\n"), 0600))
	if exit == 0 {
		require.NoError(t, err, "%s", label)
	}
	log := string(out)
	var markers []string
	for line := range strings.SplitSeq(log, "\n") {
		if marker, ok := strings.CutPrefix(line, "W3_BPLUS_SELECTED_TYPED "); ok {
			markers = append(markers, marker)
		}
	}
	return exit, markers, log
}

func w3BPlusSmallLogVerdict(t *testing.T, label, log string) string {
	t.Helper()
	matches := w3BPlusSmallCodecVerdict.FindAllStringSubmatch(log, -1)
	require.Len(t, matches, 1, "%s has no unique named codec verdict: %s", label, log)
	return matches[0][1]
}

func w3BPlusSmallCodecJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	require.NoError(t, err)
	require.LessOrEqual(t, len(data)+1, 4<<10, "oversized codec evidence: %s", path)
	require.NoError(t, os.WriteFile(path, append(data, '\n'), 0600))
}
