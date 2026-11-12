//go:build darwin || linux

package store_pebble

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func historyOutcome(i int) operationWitness {
	operation := fmt.Sprintf("retained-%06d", i)
	witness := operationWitness{Operation: operation, InputDigest: strings.Repeat("a", 64), PublicationDigest: strings.Repeat("b", 64), Epoch: 1, Versions: map[string]versionRef{}}
	for j := range 8 {
		witness.Versions[fmt.Sprint(j)] = versionRef{Repository: strings.Repeat("R", 64), View: strings.Repeat("V", 64), Version: fmt.Sprintf("version-%d", j)}
	}
	return witness
}
func seedCountedHistory(t *testing.T, c *catalog, n int) {
	t.Helper()
	checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("counter")))
	checkContract(t, c.changeRecords(t.Context(), "history count fixture", func(m *catalogManifest) error {
		for i := range n {
			witness := historyOutcome(i)
			m.Operations[witness.Operation] = witness
		}
		entry := journalFixture("counter")
		entry.LastProgress = 2
		return nativeCatalogPut(m, nativeCatalogKey("cleanup", entry.CleanupID), entry)
	}))
}
func insertCountedHistory(t *testing.T, c *catalog, i int) {
	t.Helper()
	checkContract(t, c.changeRecords(t.Context(), "one retained outcome", func(m *catalogManifest) error {
		witness := historyOutcome(i)
		m.Operations[witness.Operation] = witness
		entry := journalFixture("counter")
		entry.LastProgress = int64(i + 3)
		return nativeCatalogPut(m, nativeCatalogKey("cleanup", entry.CleanupID), entry)
	}))
}
func assertOnlyProtectedHistoryFiles(t *testing.T, c *catalog) {
	t.Helper()
	roots, err := c.historyCollectionRoots()
	checkContract(t, err)
	pages := map[string]bool{}
	for root := range roots {
		for key := range c.history.roots[root] {
			pages[key] = true
		}
	}
	entries, err := os.ReadDir(filepath.Join(c.root, "catalog"))
	checkContract(t, err)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".history") && !pages[strings.TrimSuffix(name, ".history")] {
			t.Fatal("unreachable page remains", name)
		}
		if strings.HasSuffix(name, ".json") && !roots[strings.TrimSuffix(name, ".json")] {
			t.Fatal("unreachable root remains", name)
		}
	}
}
func TestHistoryOneInsertHasBoundedPageIOAtTwoSizes(t *testing.T) {
	full := map[int]int{}
	for _, n := range []int{128, 2048} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			c := newCatalog(t)
			seedCountedHistory(t, c, n)
			full[n] = len(c.history.roots[c.pointer.Active])
			counts := map[string]int{}
			c.opts.historyIO = func(operation string) { counts[operation]++ }
			insertCountedHistory(t, c, n)
			if counts["write"] == 0 || counts["write"] > 48 || counts["write"] != counts["sync"] || counts["write"] != counts["verify"] {
				t.Fatal("whole-history I/O returned", n, full[n], counts)
			}
			if c.history.encoding.encodedValues > 2 || c.history.encoding.encodedPages > 48 {
				t.Fatal("unchanged history was encoded again", c.history.encoding.encodedValues, c.history.encoding.encodedPages)
			}
			if counts["remove"] == 0 {
				t.Fatal("obsolete pages/root not removed", counts)
			}
			t.Logf("retained=%d total-pages=%d insert-write=%d sync=%d verify=%d removed=%d", n, full[n], counts["write"], counts["sync"], counts["verify"], counts["remove"])
			assertOnlyProtectedHistoryFiles(t, c)
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			counts = map[string]int{}
			reopened.opts.historyIO = func(operation string) { counts[operation]++ }
			insertCountedHistory(t, reopened, n+1)
			if counts["write"] == 0 || counts["write"] > 48 || counts["write"] != counts["sync"] || counts["write"] != counts["verify"] {
				t.Fatal("restart lost durable page cache", counts)
			}
			if reopened.history.encoding.encodedValues > 2 || reopened.history.encoding.encodedPages > 48 {
				t.Fatal("restart re-encoded unchanged history", reopened.history.encoding.encodedValues, reopened.history.encoding.encodedPages)
			}
			assertOnlyProtectedHistoryFiles(t, reopened)
		})
	}
	if full[2048] < 4*full[128] {
		t.Fatal("fixture does not span distinct history sizes", full)
	}
}

func historyThreeAttachmentOverlap(t *testing.T) (*catalog, storage.PreparedPayloadPublication, string) {
	t.Helper()
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "overlap-three-source", "source"), "Source")
	source := b.Store.(*store)
	var states []graph.ContractInputState
	for i := range 3 {
		state := graph.ContractInputState{RepoPrefix: fmt.Sprintf("R%d", i), CheckoutID: fmt.Sprintf("actor%d", i), InputVersion: "v", InputFingerprint: fmt.Sprintf("input%d", i), Accepted: true}
		checkContract(t, source.SetContractInputStateWithWorkContext(t.Context(), nil, state, nil))
		states = append(states, state)
	}
	publishBuild(t, c, b, changesFor(b.Version))
	physical := c.primary.AtGenerationStore(source.ViewGeneration()).(*store)
	replacement, prepared := baseReplacementForAttachment(t, c, states[0])
	baseline := replacement.attempt.record.Request.Expected.Manifest
	for i, state := range states {
		target := contractTarget(t, c, physical, state, nil, fmt.Sprintf("overlap-three-%d", i))
		_, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, int64(i+1))
		checkContract(t, err)
	}
	return c, prepared, baseline
}

func TestHistoryUnpublishedBaselineSurvivesThreeAttachmentCommits(t *testing.T) {
	c, prepared, baseline := historyThreeAttachmentOverlap(t)
	oldPages := c.history.roots[baseline]
	if c.pointer.Active == baseline || c.pointer.Previous == baseline {
		t.Fatal("baseline did not fall outside the two ordinary roots")
	}
	if _, err := os.Stat(filepath.Join(c.root, "catalog", baseline+".json")); err != nil {
		t.Fatal("live request baseline collected", err)
	}
	for key := range oldPages {
		if _, err := os.Stat(filepath.Join(c.root, "catalog", key+".history")); err != nil {
			t.Fatal("live baseline page collected", err)
		}
	}
	checkContract(t, prepared.Publish(t.Context(), 10))
	if _, err := os.Stat(filepath.Join(c.root, "catalog", baseline+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("finished request root remains", err)
	}
	removed := 0
	protected := map[string]bool{}
	for _, root := range []string{c.pointer.Active, c.pointer.Previous} {
		for key := range c.history.roots[root] {
			protected[key] = true
		}
	}
	for key := range oldPages {
		if !protected[key] {
			removed++
			if _, err := os.Stat(filepath.Join(c.root, "catalog", key+".history")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("finished baseline page remains", err)
			}
		}
	}
	if removed == 0 {
		t.Fatal("fixture did not have a collectable baseline page")
	}
}
func TestHistoryReaderPinRetainsOldRoot(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "pin-history", "base"), "Base")
	publishBuild(t, c, b, changesFor(b.Version))
	pin := mustPin(t, c)
	root := pin.Manifest
	for i := range 3 {
		entry := journalFixture("pin")
		entry.LastProgress = int64(i)
		checkContract(t, c.UpsertCleanupEntry(t.Context(), entry))
	}
	if _, err := os.Stat(filepath.Join(c.root, "catalog", root+".json")); err != nil {
		t.Fatal("actual pin root collected", err)
	}
	checkContract(t, pin.Release())
	entry := journalFixture("pin")
	entry.LastProgress = 99
	checkContract(t, c.UpsertCleanupEntry(t.Context(), entry))
	if _, err := os.Stat(filepath.Join(c.root, "catalog", root+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("released pin root retained", err)
	}
}
func TestHistoryCollectionResumesAfterProcessCrash(t *testing.T) {
	c := newCatalog(t)
	seedCountedHistory(t, c, 128)
	insertCountedHistory(t, c, 128)
	root := c.root
	checkContract(t, c.Close())
	recoveryProcess(t, root, "history-gc-interrupt", "")
	recoveryProcess(t, root, "history-gc-verify", "")
}
func historyGCRecoveryProcess(t *testing.T, c *catalog, mode string) {
	if mode == "history-gc-interrupt" {
		c.opts.historyIO = func(operation string) {
			if operation == "remove" {
				os.Exit(0)
			}
		}
		insertCountedHistory(t, c, 129)
		t.Fatal("collection made no before-crash progress")
	}
	assertOnlyProtectedHistoryFiles(t, c)
	insertCountedHistory(t, c, 130)
	assertOnlyProtectedHistoryFiles(t, c)
}

func TestHistoryFallbackLoadsRequestRootsBeforeCollection(t *testing.T) {
	for _, kind := range []string{"terminal", "malformed"} {
		t.Run(kind, func(t *testing.T) {
			c, prepared, baseline := historyThreeAttachmentOverlap(t)
			root := c.root
			if kind == "malformed" {
				operation := prepared.(*preparedBasePublication).candidate.attempt.record.Request.Operation
				checkContract(t, os.WriteFile(filepath.Join(root, "builds", digest([]byte(operation)), "failure.json"), []byte(`{"unknown":true}`), 0600))
			}
			var wire catalogManifest
			_, err := readJSON(filepath.Join(root, "catalog", c.pointer.Active+".json"), &wire)
			checkContract(t, err)
			checkContract(t, c.Close())
			checkContract(t, os.WriteFile(filepath.Join(root, "catalog", wire.HistoryRoot+".history"), []byte(`{"format":`), 0600))
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			if reopened.pointer.Witness.RecoveredFrom == "" {
				t.Fatal("fixture did not perform fallback")
			}
			_, err = os.Stat(filepath.Join(root, "catalog", baseline+".json"))
			if kind == "terminal" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("fallback retained ended prior request root", err)
				}
			} else if err != nil {
				t.Fatal("fallback collected an undiscovered uncertain request root", err)
			}
		})
	}
}

func TestHistoryOpenSnapshotPinBlocksOwnerClose(t *testing.T) {
	c := newCatalog(t)
	checkContract(t, c.UpsertCleanupEntry(t.Context(), journalFixture("snapshot")))
	c.mu.Lock()
	c.pinHistoryRoot(c.pointer.Active)
	c.mu.Unlock()
	if err := c.Close(); !errors.Is(err, storage.ErrPayloadGenerationInUse) {
		t.Fatal("owner closed an admitted snapshot", err)
	}
	c.mu.Lock()
	c.releaseHistoryRoot(c.pointer.Active)
	c.mu.Unlock()
	checkContract(t, c.Close())
}

func TestHistoryCollectionNeverDeletesUnknownSibling(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			name := digest([]byte("unknown")) + ".history"
			path := filepath.Join(c.root, "catalog", name)
			if kind == "directory" {
				checkContract(t, os.Mkdir(path, 0700))
			} else {
				checkContract(t, os.Symlink("unrelated", path))
			}
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			if _, err := os.Lstat(path); err != nil {
				t.Fatal("unknown sibling removed", err)
			}
			// A native filename remembered earlier also loses deletion authority if its
			// final object changes type. Validate the whole inventory before any unlink.
			reopened.mu.Lock()
			reopened.rememberHistoryFile(name)
			reopened.mu.Unlock()
			reopened.identity.writeMu.Lock()
			reopened.mu.Lock()
			err = reopened.collectCatalogHistory()
			reopened.mu.Unlock()
			reopened.identity.writeMu.Unlock()
			if err == nil {
				t.Fatal("changed physical ownership accepted")
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatal("changed object removed", err)
			}
		})
	}
}
