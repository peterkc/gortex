//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestHistoryRootResourceCapPrecedesDigestDamage(t *testing.T) {
	c := newCatalog(t)
	checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("before-cap")))
	root, pointer := c.root, c.pointer
	checkContract(t, c.Close())
	raw := make([]byte, maxCatalogBytes+2)
	key := digest(raw)
	checkContract(t, os.WriteFile(filepath.Join(root, "catalog", key+".json"), raw, 0600))
	pointer.Previous, pointer.Active = pointer.Active, key
	pointer.Checksum = pointerChecksum(pointer)
	before, err := json.Marshal(pointer)
	checkContract(t, err)
	checkContract(t, os.WriteFile(filepath.Join(root, "current"), before, 0600))
	next, err := openCatalog(root, catalogOptions{})
	if next != nil {
		checkContract(t, next.Close())
	}
	wantKind(t, err, resourceCap)
	after, err := os.ReadFile(filepath.Join(root, "current"))
	checkContract(t, err)
	if string(before) != string(after) {
		t.Fatal("root cap incorrectly authorized fallback")
	}
}
