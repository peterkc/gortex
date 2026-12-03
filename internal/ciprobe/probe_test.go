package ciprobe

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestCIEvidenceProbe writes the valid file set that inventory.txt lists
// into GORTEX_CI_EVIDENCE_DIR and then fails on purpose, so the evidence is
// uploaded from a failed job and the verifier must refuse it unless told
// to accept a failed test.
func TestCIEvidenceProbe(t *testing.T) {
	dir := os.Getenv("GORTEX_CI_EVIDENCE_DIR")
	if dir == "" {
		t.Skip("GORTEX_CI_EVIDENCE_DIR is empty")
	}
	writeFile(t, filepath.Join(dir, "small.txt"), []byte("fork-test evidence probe\n"))
	writeFile(t, filepath.Join(dir, "sub", "big.bin"), bytes.Repeat([]byte("0123456789abcdef"), 1<<17))
	t.Error("deliberate failure for the evidence probe")
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
