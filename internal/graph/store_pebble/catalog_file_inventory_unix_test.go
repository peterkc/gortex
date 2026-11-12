//go:build darwin || linux

package store_pebble

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCatalogFileInventoryKeepsOwnedPaths(t *testing.T) {
	root := t.TempDir()
	owned := []string{
		"OWNER", "builds/attempt/attempt.json", "catalog/manifest.json",
		"builds/attempt/nested/private/kept.json", "catalog/attempt/private/kept.json",
		"catalog/primary/字.json", "catalog/sealed/graph/kept.json", "current",
		"objects/sealed/nested/graph/kept.json", "objects/sealed/seal.json", "unexpected",
	}
	slices.Sort(owned)
	pebbleFiles := []string{"primary/OPTIONS-000003", "builds/attempt/private/000002.log", "objects/sealed/graph/MANIFEST-000001"}
	for _, name := range append(slices.Clone(owned), pebbleFiles...) {
		path := filepath.Join(root, filepath.FromSlash(name))
		checkContract(t, os.MkdirAll(filepath.Dir(path), 0700))
		checkContract(t, writeSyncedJSON(path, struct{}{}))
	}
	if got := fileNames(t, root); !slices.Equal(got, owned) {
		t.Fatalf("catalog files=%q, want %q", got, owned)
	}
	for _, name := range pebbleFiles {
		checkContract(t, os.Remove(filepath.Join(root, filepath.FromSlash(name))))
	}
	if got := fileNames(t, root); !slices.Equal(got, owned) {
		t.Fatalf("primary cleanup changed catalog files: %q", got)
	}
	for _, directory := range []string{"catalog", "builds", "objects"} {
		t.Run(directory, func(t *testing.T) {
			path := filepath.Join(root, directory, "stray.json")
			checkContract(t, writeSyncedJSON(path, struct{}{}))
			want := append(slices.Clone(owned), directory+"/stray.json")
			slices.Sort(want)
			if got := fileNames(t, root); !slices.Equal(got, want) {
				t.Fatalf("stray catalog file not retained: %q, want %q", got, want)
			}
			checkContract(t, os.Remove(path))
		})
	}
}
