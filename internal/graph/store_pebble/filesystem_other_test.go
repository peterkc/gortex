//go:build !darwin && !linux

package store_pebble

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestCatalogUnsupportedPlatformRefuses(t *testing.T) {
	c, err := openCatalog(filepath.Join(t.TempDir(), "store"), catalogOptions{})
	if c != nil {
		if closeErr := c.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Fatal("unsupported platform opened a catalog")
	}
	var typed *lifecycleError
	if !errors.As(err, &typed) || typed.Kind != unsupported {
		t.Fatalf("open error=%v, want unsupported kind", err)
	}
}
