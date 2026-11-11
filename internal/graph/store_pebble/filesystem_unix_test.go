//go:build darwin || linux

package store_pebble

import (
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
)

func TestFilesystemContractRefusals(t *testing.T) {
	if localFilesystem(unix.Statfs_t{}) {
		t.Fatal("unknown filesystem accepted")
	}
	if err := supportedFilesystem(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing filesystem path accepted")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if c, err := openCatalog(file, catalogOptions{}); err == nil {
		c.Close()
		t.Fatal("non-directory store root accepted")
	} else {
		wantKind(t, err, ioFailure)
	}
}
