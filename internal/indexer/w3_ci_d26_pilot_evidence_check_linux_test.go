package indexer

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestW3D26PilotEvidenceInventory(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"refusal", []string{"fallback/refusal.json", "streams-summary.json"}},
		{"normal", []string{"fallback/lineage.ndjson", "fallback/owner.json", "fallback/worker.json", "streams-summary.json"}},
		{"mixed", nil},
		{"malformed", nil},
		{"symlink", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			arm := filepath.Join(root, "arm")
			fallback := filepath.Join(arm, "fallback")
			streams := filepath.Join(arm, "streams")
			evidence := filepath.Join(root, "evidence")
			for _, dir := range []string{arm, fallback, streams, evidence} {
				require.NoError(t, os.Mkdir(dir, 0o700))
			}
			stream := filepath.Join(streams, "product-complete.ndjson")
			require.NoError(t, os.WriteFile(stream, []byte("abc"), 0o600))
			toggleSHA := strings.Repeat("a", 64)
			peaks := map[string]uint64{}
			for _, tier := range w3D26PilotTiers {
				peaks[tier] = 0
			}
			write := func(name string, obj any) []byte {
				t.Helper()
				raw, err := json.Marshal(obj)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(fallback, name), raw, 0o600))
				return raw
			}
			if tc.name == "normal" || tc.name == "mixed" {
				counts, completed := map[string]uint64{}, map[string]bool{}
				for _, tier := range w3D26PilotTiers {
					counts[tier], completed[tier] = 0, true
				}
				require.NoError(t, os.WriteFile(filepath.Join(fallback, "lineage.ndjson"), nil, 0o600))
				worker := write("worker.json", map[string]any{
					"schema": "b2-fallback-exact-worker/2", "toggle_sha256": toggleSHA,
					"pid": 123, "lease": root, "lineage_sha256": w3D26PilotDigest(nil),
					"chooser_event_diagnostics": counts,
					"high_water_bytes": 0, "budget_bytes": 1<<30, "tier_high_water_bytes": peaks, "shared_high_water_bytes": 0,
					"report": map[string]any{"Counts": counts, "Completed": completed, "Invalid": map[string]bool{}, "Finished": true},
				})
				write("owner.json", map[string]any{
					"schema": "b2-fallback-exact-owner/1", "toggle_sha256": toggleSHA,
					"pid": 123, "lease": root, "child_exit": 0, "stage_sha256": map[string]string{},
					"terminal_sha256": "", "worker_sha256": w3D26PilotDigest(worker),
				})
			}
			if tc.name == "refusal" || tc.name == "mixed" || tc.name == "malformed" {
				peak := 17
				if tc.name == "malformed" {
					peak = (1 << 30) + 1
				}
				write("refusal.json", map[string]any{
					"schema": "b2-fallback-exact-refusal/1", "toggle_sha256": toggleSHA,
					"pid": 123, "reason": "budget", "tier": "V1", "high_water_bytes": peak, "budget_bytes": 1 << 30, "tier_high_water_bytes": peaks, "shared_high_water_bytes": 0,
				})
			}
			if tc.name == "symlink" {
				require.NoError(t, os.Symlink(stream, filepath.Join(fallback, "refusal.json")))
			}
			err = w3D26PilotPack(evidence, arm, toggleSHA)
			out, listErr := os.ReadDir(evidence)
			require.NoError(t, listErr)
			if tc.want == nil {
				require.Error(t, err)
				require.Empty(t, out)
				return
			}
			require.NoError(t, err)
			require.Len(t, out, 1)
			require.Equal(t, "d26-pilot-receipts.tar.gz", out[0].Name())
			path := filepath.Join(evidence, out[0].Name())
			got, summary := w3D26ReadTestArtifact(t, path)
			require.Equal(t, tc.want, got)
			require.JSONEq(t, `{"product-complete.ndjson":3}`, summary)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(stream, []byte("changed"), 0o600))
			require.Error(t, w3D26PilotPack(evidence, arm, toggleSHA))
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func w3D26ReadTestArtifact(t *testing.T, path string) (names []string, summary string) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, summary
		}
		require.NoError(t, err)
		names = append(names, h.Name)
		if h.Name == "streams-summary.json" {
			raw, err := io.ReadAll(tr)
			require.NoError(t, err)
			summary = string(raw)
		}
	}
}
