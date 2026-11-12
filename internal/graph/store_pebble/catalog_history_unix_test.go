//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

const historyFixtureAttachments = 64
const historyFixtureBuilds = 100

func catalogHistoryFixture(t *testing.T, c *catalog) {
	t.Helper()
	nativeCatalogFixture(t, c)
	ref := nativeRef(t, c, "history")
	b, err := c.Begin(t.Context(), requestFor(c, "history-source", "source"))
	checkContract(t, err)
	s := b.Store.(*store)
	witnesses := make([]graph.ContractInputWitness, historyFixtureAttachments)
	work := make([]graph.ContractWork, historyFixtureAttachments)
	for i := range witnesses {
		state := graph.ContractInputState{RepoPrefix: fmt.Sprintf("R-%03d", i), CheckoutID: fmt.Sprintf("actor-%03d", i), InputVersion: fmt.Sprintf("input-%03d", i), InputFingerprint: fmt.Sprintf("fingerprint-%03d", i), Accepted: true}
		row := workFixture(fmt.Sprintf("work-%03d", i))
		row.RepoPrefix, row.CheckoutID, row.OriginGeneration = state.RepoPrefix, state.CheckoutID, s.ViewGeneration()
		checkContract(t, s.SetContractInputStateWithWorkContext(t.Context(), nil, state, []graph.ContractWork{row}))
		witnesses[i] = graph.ContractInputWitness{GenerationID: s.ViewGeneration(), State: state, Found: true}
		work[i] = row
	}
	publishBuild(t, c, b, changesFor(b.Version))
	physical := c.primary.AtGenerationStore(s.ViewGeneration()).(*store)
	targets := make([]storage.ContractAttachmentPublishTarget, len(witnesses))
	for i, witness := range witnesses {
		targets[i] = contractTarget(t, c, physical, witness.State, []graph.ContractWork{work[i]}, fmt.Sprintf("history-analysis-%03d", i))
	}
	_, err = c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), targets, 20)
	checkContract(t, err)
	// Bulk seed completed rows through the normal guarded transition. These
	// are the same validated terminal envelopes as repeated failed builds;
	// no expiry or test-only production cap is introduced.
	checkContract(t, c.changeRecords(t.Context(), "retained history fixture", func(m *catalogManifest) error {
		for i := range historyFixtureBuilds {
			build := nativeRefBuild(ref, fmt.Sprintf("history-%03d", i))
			build.State = storage.ViewGenerationFailed
			if err := nativeCatalogPut(m, nativeCatalogKey("ref-build", build.BuildID), build); err != nil {
				return err
			}
			if err := nativeCatalogPut(m, nativeCatalogKey("ref-token", build.BuildToken), build.BuildID); err != nil {
				return err
			}
			replay := b.attempt.record.Request
			replay.Operation = fmt.Sprintf("history-operation-%03d", i)
			_, inputDigest, err := captureBuildRequest(replay)
			if err != nil {
				return err
			}
			witness := m.Operations["history-source"]
			witness.Operation, witness.InputDigest = replay.Operation, inputDigest
			m.Operations[witness.Operation] = witness
		}
		return nil
	}))
}

func verifyCatalogHistory(t *testing.T, c *catalog) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.root, "catalog", c.pointer.Active+".json"))
	checkContract(t, err)
	if len(raw) > 64<<10 {
		t.Fatalf("lifetime history grew the root manifest: %d bytes", len(raw))
	}
	t.Logf("manifest bytes=%d, attachments=%d, terminal ref builds=%d", len(raw), len(c.manifest.Attachments), historyFixtureBuilds)
	var wire catalogManifest
	checkContract(t, json.Unmarshal(raw, &wire))
	if !validDigest(wire.HistoryRoot) || len(wire.Operations) != 0 || len(wire.Attachments) != 0 || len(wire.PublishedInputs) != 0 || len(wire.PublishedSources) != 0 || len(wire.SealedGenerations) != 0 || len(wire.CleanupFences) != 0 {
		t.Fatal("retained history or an exact index stayed inline")
	}
	for key := range wire.Records {
		if strings.HasPrefix(key, nativeCatalogPrefix+"ref-build/") || strings.HasPrefix(key, nativeCatalogPrefix+"ref-token/") {
			t.Fatal("ref build or token evidence stayed inline")
		}
	}
	if len(c.manifest.Attachments) != historyFixtureAttachments || len(c.manifest.PublishedInputs) != historyFixtureAttachments || len(c.manifest.PublishedSources) != historyFixtureAttachments {
		t.Fatal("history lost attachment headers or either exact index")
	}
	for _, i := range []int{0, historyFixtureAttachments - 1} {
		key := graph.ContractAttachmentKey{RepoPrefix: fmt.Sprintf("R-%03d", i), CheckoutID: fmt.Sprintf("actor-%03d", i), InputVersion: fmt.Sprintf("input-%03d", i), InputFingerprint: fmt.Sprintf("fingerprint-%03d", i)}
		got, err := c.primary.GetContractAttachmentContext(t.Context(), key)
		checkContract(t, err)
		if got == nil || !slices.Equal(got.CompletedTokens, []string{fmt.Sprintf("work-%03d", i)}) {
			t.Fatal("exact attachment lost work acknowledgment", got)
		}
	}
	ref := readRef(t, c, "history")
	used := readRefBuild(t, c, "history-000")
	before := catalogState(t, c)
	for _, mode := range []string{"token", "id"} {
		next := nativeRefBuild(ref, "fresh-"+mode)
		if mode == "token" {
			next.BuildToken = used.BuildToken
		} else {
			next.BuildID = used.BuildID
		}
		_, err := c.ClaimRefViewBuild(t.Context(), next, 0)
		if !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatal("old token/build ID was reusable through history", mode, err)
		}
	}
	var attempt attemptRecord
	_, err = readJSON(filepath.Join(c.root, "builds", digest([]byte("history-source")), "attempt.json"), &attempt)
	checkContract(t, err)
	replay, err := c.Begin(t.Context(), attempt.Request)
	checkContract(t, err)
	if replay.Store != nil || replay.Completed == nil || replay.Completed.Operation != "history-source" {
		t.Fatal("known selected outcome did not replay through history")
	}
	wrong := attempt.Request
	wrong.Inputs.SourceManifest += "changed"
	_, err = c.Begin(t.Context(), wrong)
	wantKind(t, err, invalidInput)
	_, err = c.Operation(t.Context(), "never-recorded")
	wantKind(t, err, invalidInput)
	if before != catalogState(t, c) {
		t.Fatal("history refusal or replay changed the catalog")
	}
}

func TestCatalogHistoryGrowthKeepsTransitionsAndRootBounded(t *testing.T) {
	c := newCatalog(t)
	catalogHistoryFixture(t, c)
	verifyCatalogHistory(t, c)
	family, _, err := c.GetRepositoryFamily(t.Context(), "family-R")
	checkContract(t, err)
	family.LastSeen = 30
	checkContract(t, c.UpsertRepositoryFamily(t.Context(), family))
	verifyCatalogHistory(t, c)
	root := c.root
	checkContract(t, c.Close())
	recoveryProcess(t, root, "history-verify", "")
}

func historyRecoveryProcess(t *testing.T, c *catalog, mode, point string) {
	t.Helper()
	if mode == "history-interrupt" {
		c.opts.faultHook = func(name string) error {
			if name == point {
				os.Exit(0)
			}
			return nil
		}
		family, _, err := c.GetRepositoryFamily(t.Context(), "family-R")
		checkContract(t, err)
		family.LastSeen = 99
		checkContract(t, c.UpsertRepositoryFamily(t.Context(), family))
		t.Fatal("history fault point not reached", point)
	}
	verifyCatalogHistory(t, c)
	family, _, err := c.GetRepositoryFamily(t.Context(), "family-R")
	checkContract(t, err)
	if point != "" {
		want := int64(15)
		if point == "pointer_replace" || point == "pointer_parent_sync" {
			want = 99
		}
		if family.LastSeen != want {
			t.Fatal("history recovery selected a partial transition", family.LastSeen, want)
		}
	}
	family.LastSeen++
	checkContract(t, c.UpsertRepositoryFamily(t.Context(), family))
	verifyCatalogHistory(t, c)
}

func TestCatalogHistoryPageFaultsRecoverInNewProcess(t *testing.T) {
	c := newCatalog(t)
	catalogHistoryFixture(t, c)
	checkContract(t, c.Close())
	for _, point := range baseFaultPoints[7:] {
		t.Run(point, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			checkContract(t, os.Mkdir(root, 0700))
			checkContract(t, os.CopyFS(root, os.DirFS(c.root)))
			recoveryProcess(t, root, "history-interrupt", point)
			recoveryProcess(t, root, "history-verify", point)
		})
	}
}

func TestHistoryObjectsRefuseOversizedBeforeWriting(t *testing.T) {
	c := newCatalog(t)
	large := make([]byte, maxCatalogBytes+1)
	for _, mode := range []string{"manifest", "page"} {
		t.Run(mode, func(t *testing.T) {
			before := fileNames(t, c.root)
			raw, pages := []byte(`{}`), map[string][]byte{}
			if mode == "manifest" {
				raw = large
			} else {
				pages[digest(large)] = large
			}
			wantKind(t, c.writeCatalogManifestObjects(".manifest-too-large", raw, pages), resourceCap)
			if !slices.Equal(before, fileNames(t, c.root)) {
				t.Fatal("oversized history write created an object")
			}
		})
	}
}

func TestHistoryPageDamageAndOperationalRefusals(t *testing.T) {
	for _, mode := range []string{"missing", "digest", "torn", "permission", "symlink", "valid-digest-malformed"} {
		t.Run(mode, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "before", "V0"), "Before")
			publishBuild(t, c, b, changesFor(b.Version))
			b = startBuild(t, c, requestFor(c, "after", "V1"), "After")
			publishBuild(t, c, b, changesFor(b.Version))
			pointer, root := c.pointer, c.root
			checkContract(t, c.Close())
			var wire catalogManifest
			_, err := readJSON(filepath.Join(root, "catalog", pointer.Active+".json"), &wire)
			checkContract(t, err)
			path := filepath.Join(root, "catalog", wire.HistoryRoot+".history")
			switch mode {
			case "missing":
				checkContract(t, os.Remove(path))
			case "digest":
				raw, err := os.ReadFile(path)
				checkContract(t, err)
				checkContract(t, os.WriteFile(path, append(raw, ' '), 0600))
			case "torn":
				checkContract(t, os.WriteFile(path, []byte(`{"format":`), 0600))
			case "permission":
				checkContract(t, os.Chmod(path, 0000))
				t.Cleanup(func() { checkContract(t, os.Chmod(path, 0600)) })
				if f, err := os.Open(path); err == nil {
					checkContract(t, f.Close())
					t.Skip("filesystem permits reading chmod 0000 files")
				} else if !errors.Is(err, os.ErrPermission) {
					t.Fatal(err)
				}
			case "symlink":
				checkContract(t, os.Rename(path, path+".original"))
				checkContract(t, os.Symlink(filepath.Base(path)+".original", path))
			case "valid-digest-malformed":
				raw := []byte(fmt.Sprintf(`{"format":%d,"entries":[],"unexpected":true}`, catalogFormat))
				wire.HistoryRoot = digest(raw)
				checkContract(t, os.WriteFile(filepath.Join(root, "catalog", wire.HistoryRoot+".history"), raw, 0600))
				raw, err = json.Marshal(wire)
				checkContract(t, err)
				pointer.Active = digest(raw)
				checkContract(t, os.WriteFile(filepath.Join(root, "catalog", pointer.Active+".json"), raw, 0600))
				pointer.Checksum = pointerChecksum(pointer)
				raw, err = json.Marshal(pointer)
				checkContract(t, err)
				checkContract(t, os.WriteFile(filepath.Join(root, "current"), raw, 0600))
			}
			before, err := os.ReadFile(filepath.Join(root, "current"))
			checkContract(t, err)
			next, err := openCatalog(root, catalogOptions{})
			if mode == "missing" || mode == "digest" || mode == "torn" {
				checkContract(t, err)
				defer func() { checkContract(t, next.Close()) }()
				if next.pointer.Witness.RecoveredFrom != pointer.Active || next.pointer.Previous != "" {
					t.Fatal("page damage did not commit one whole fallback")
				}
				pin, err := next.Open(t.Context(), "checkout-A")
				checkContract(t, err)
				if pin.Reader.GetNode("R:a").Name != "Before" {
					t.Fatal("page damage mixed the selected publication")
				}
				checkContract(t, pin.Release())
				return
			}
			if next != nil {
				checkContract(t, next.Close())
			}
			wantKind(t, err, corruptPayload)
			if mode == "permission" && !errors.Is(err, os.ErrPermission) {
				t.Fatal("lost permission cause", err)
			}
			after, readErr := os.ReadFile(filepath.Join(root, "current"))
			checkContract(t, readErr)
			if string(before) != string(after) {
				t.Fatal("non-damage history failure replaced current")
			}
		})
	}
}

func TestHistoryIndexAndPageSizesStayBounded(t *testing.T) {
	c := newCatalog(t)
	m := emptyManifest()
	m.Epoch = 1
	for i := range 1024 {
		operation := fmt.Sprintf("nested/operation-字-%04d", i)
		witness := operationWitness{Operation: operation, InputDigest: strings.Repeat("a", 64), PublicationDigest: strings.Repeat("b", 64), Epoch: 1, Versions: map[string]versionRef{}}
		for j := range 8 {
			witness.Versions[fmt.Sprint(j)] = versionRef{Repository: strings.Repeat("R", 64), View: strings.Repeat("V", 64), Version: fmt.Sprintf("version-%d", j)}
		}
		m.Operations[operation] = witness
	}
	raw, pages, err := marshalCatalogHistory(m)
	checkContract(t, err)
	if len(pages) <= historyPageFanout || len(raw) > 4096 || len(m.Operations) != 1024 {
		t.Fatal("fixture did not cross one bounded index or mutated logical history", len(pages), len(raw), len(m.Operations))
	}
	var wire catalogManifest
	checkContract(t, json.Unmarshal(raw, &wire))
	for key, body := range pages {
		var page catalogHistoryPage
		checkContract(t, json.Unmarshal(body, &page))
		if digest(body) != key || len(body) > historyPageBytes || len(page.Children) > historyPageFanout {
			t.Fatal("unbounded or unauthenticated history page", key, len(body), len(page.Children))
		}
	}
	checkContract(t, c.writeCatalogManifestObjects(".manifest-index-test", raw, pages))
	_, err = c.loadCatalogHistory(&wire, wire.HistoryRoot)
	checkContract(t, err)
	if !reflect.DeepEqual(wire.Operations, m.Operations) {
		t.Fatal("multi-level history index lost an exact operation")
	}
	other, again, err := marshalCatalogHistory(m)
	checkContract(t, err)
	if string(raw) != string(other) || !reflect.DeepEqual(pages, again) {
		t.Fatal("history pages depend on map iteration order")
	}
}
