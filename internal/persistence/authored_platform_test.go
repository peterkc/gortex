//go:build !darwin && !linux

package persistence

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAuthoredStorePlatformRefusal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	store, err := OpenAuthoredStore(dir)
	if store != nil || !errors.Is(err, ErrAuthoredUnsupportedPlatform) {
		t.Fatalf("got %v, %v; want platform refusal", store, err)
	}
	if _, err = os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsupported open touched directory: %v", err)
	}
	// Even an invalid input gets the platform error before path validation/I/O.
	if _, err = OpenAuthoredStore(""); !errors.Is(err, ErrAuthoredUnsupportedPlatform) {
		t.Fatalf("empty path: %v", err)
	}
}
