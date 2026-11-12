//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestHistoryTempSyncPrecedesFinalName(t *testing.T) {
	c := newCatalog(t)
	entry := catalogHistoryEntry{Key: "o:new", Value: json.RawMessage(`{"operation":"new"}`)}
	_, pages, err := packCatalogHistory([]catalogHistoryEntry{entry})
	checkContract(t, err)
	var events []string
	c.opts.historyIO = func(operation string) { events = append(events, operation) }
	checkContract(t, c.writeCatalogManifestObjects(".manifest-sync-order", []byte(`{}`), pages))
	if !reflect.DeepEqual(events, []string{"write", "sync", "rename", "verify"}) {
		t.Fatal("page installed before temp sync", events)
	}
}
func TestHistoryCommitRepairsDamagedExistingPage(t *testing.T) {
	for _, damage := range []string{"empty", "torn", "mismatch"} {
		t.Run(damage, func(t *testing.T) {
			c := newCatalog(t)
			m := cloneManifest(c.manifest)
			m.Epoch++
			m.Predecessor = c.pointer.Active
			witness := operationWitness{Operation: "repair", CatalogTransition: true, InputDigest: strings.Repeat("a", 64), PublicationDigest: strings.Repeat("b", 64), Epoch: m.Epoch, Predecessor: m.Predecessor, Versions: map[string]versionRef{}}
			retainOperationWitness(&m, witness)
			_, pages, err := marshalCatalogHistory(m)
			checkContract(t, err)
			if len(pages) != 1 {
				t.Fatal("fixture is not one known page")
			}
			var root string
			for key := range pages {
				root = key
			}
			body := []byte{}
			if damage == "torn" {
				body = []byte(`{"format":`)
			} else if damage == "mismatch" {
				body = []byte(`{}`)
			}
			path := filepath.Join(c.root, "catalog", root+".history")
			checkContract(t, os.WriteFile(path, body, 0600))
			checkContract(t, c.commitManifest(t.Context(), m, witness, versionRef{}))
			got, err := os.ReadFile(path)
			checkContract(t, err)
			if string(got) != string(pages[root]) {
				t.Fatal("known page bytes not repaired")
			}
			_, _, err = c.readHistoryPage(root)
			checkContract(t, err)
			storeRoot := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(storeRoot, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			checkContract(t, reopened.UpsertCleanupEntry(t.Context(), journalFixture("after-repair")))
		})
	}
}
func TestHistoryExistingPageOperationalRefusals(t *testing.T) {
	c := newCatalog(t)
	root, pages, err := packCatalogHistory([]catalogHistoryEntry{{Key: "o:orphan", Value: json.RawMessage(`{"operation":"orphan"}`)}})
	checkContract(t, err)
	path := filepath.Join(c.root, "catalog", root+".history")
	checkContract(t, os.Symlink("unrelated", path))
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.writeCatalogManifestObjects(".manifest-refuse", []byte(`{}`), pages); err == nil {
		t.Fatal("symlink page replaced")
	}
	nativeUnchanged(t, c, before, files)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		t.Fatal("symlink removed")
	}
}
