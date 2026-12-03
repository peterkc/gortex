package ciprobe

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestCIEvidenceProbe writes a file set that breaks inventory.txt in a
// different way on each runner, so the evidence check must refuse every
// job before upload: an extra file on linux/arm64, a symlink in place of
// small.txt on linux/amd64, and no sub/big.bin on Windows.
func TestCIEvidenceProbe(t *testing.T) {
	dir := os.Getenv("GORTEX_CI_EVIDENCE_DIR")
	if dir == "" {
		t.Skip("GORTEX_CI_EVIDENCE_DIR is empty")
	}
	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<17)
	switch {
	case runtime.GOOS == "linux" && runtime.GOARCH == "arm64":
		writeFile(t, filepath.Join(dir, "small.txt"), []byte("fork-test evidence probe\n"))
		writeFile(t, filepath.Join(dir, "sub", "big.bin"), big)
		writeFile(t, filepath.Join(dir, "extra.txt"), []byte("unlisted\n"))
	case runtime.GOOS == "linux":
		writeFile(t, filepath.Join(dir, "sub", "big.bin"), big)
		if err := os.Symlink(filepath.Join("sub", "big.bin"), filepath.Join(dir, "small.txt")); err != nil {
			t.Fatal(err)
		}
	default:
		writeFile(t, filepath.Join(dir, "small.txt"), []byte("fork-test evidence probe\n"))
	}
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
