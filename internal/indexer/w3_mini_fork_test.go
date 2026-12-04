// Disposable fork-test bridge. Never land this in Product.
package indexer

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestW3MiniFork(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "arm64" || runtime.Version() != "go1.27.3" {
		t.Fatalf("wrong mini runtime: %s/%s %s", runtime.GOOS, runtime.GOARCH, runtime.Version())
	}
	out := os.Getenv("GORTEX_CI_EVIDENCE_DIR")
	if !filepath.IsAbs(out) {
		t.Fatal("mini requires the fork-test evidence staging directory")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	packet, err := filepath.Abs("testdata/w3-mini")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/usr/bin/python3", "-I", "-B", filepath.Join(packet, "mini.py"), binary, out)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "W3_MINI_GO_VERSION="+runtime.Version())
	if err := cmd.Run(); err != nil {
		t.Fatalf("mini stopped: %v", err)
	}
}
