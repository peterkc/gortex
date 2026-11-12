//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHistoryCollectionFailureDoesNotFailCommittedEffectOrOwner(t *testing.T) {
	c := newCatalog(t)
	name := digest([]byte("unreachable")) + ".history"
	orphan := filepath.Join(c.root, "catalog", name)
	checkContract(t, os.WriteFile(orphan, []byte("unreachable"), 0600))
	c.mu.Lock()
	c.rememberHistoryFile(name)
	c.mu.Unlock()
	blocked, attempts := true, 0
	remove := func(path string) error {
		if path == orphan {
			attempts++
			if blocked {
				return &os.PathError{Op: "unlink", Path: path, Err: os.ErrPermission}
			}
		}
		return os.Remove(path)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	c.opts.historyRemove = remove
	for _, id := range []string{"first", "second"} {
		entry := journalFixture(id)
		checkContract(t, c.UpsertCleanupEntry(t.Context(), entry))
		if _, found, err := c.GetCleanupEntry(t.Context(), entry.CleanupID); err != nil || !found || c.uncertain {
			t.Fatal("collection failed a committed result", found, err, c.uncertain)
		}
	}
	if !c.history.known[name] || attempts < 2 {
		t.Fatal("failed deletion inventory was not retained/retried", attempts)
	}
	checkContract(t, c.Recover(t.Context()))
	if strings.Count(logs.String(), "catalog history collection deferred") != 1 {
		t.Fatal("persistent collection failure was not logged once", logs.String())
	}
	root := c.root
	checkContract(t, c.Close())
	next, err := openCatalog(root, catalogOptions{historyRemove: remove})
	checkContract(t, err)
	defer func() { checkContract(t, next.Close()) }()
	if next.uncertain || !next.history.known[name] {
		t.Fatal("collection blocked healthy reopen or lost inventory")
	}
	if strings.Count(logs.String(), "catalog history collection deferred") != 2 {
		t.Fatal("new owner did not report its continuing failure once", logs.String())
	}
	next.identity.writeMu.Lock()
	next.mu.Lock()
	err = next.collectCatalogHistory()
	next.mu.Unlock()
	next.identity.writeMu.Unlock()
	if !errors.Is(err, os.ErrPermission) {
		t.Fatal("direct collection did not report unlink failure", err)
	}
	beforeAttempts := attempts
	blocked = false
	checkContract(t, next.UpsertCleanupEntry(t.Context(), journalFixture("after-repair")))
	if attempts <= beforeAttempts {
		t.Fatal("later commit did not retry collection")
	}
	if _, err := os.Lstat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retry did not collect exact orphan", err)
	}
	if next.history.known[name] || next.history.collectionWarned {
		t.Fatal("successful cleanup retained failure state")
	}
}
