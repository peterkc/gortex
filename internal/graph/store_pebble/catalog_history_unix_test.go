//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
			m.changed("witness/" + witness.Operation)
		}
		return nil
	}))
}

func verifyCatalogHistory(t *testing.T, c *catalog) {
	t.Helper()
	raw, err := json.Marshal(c.native.header)
	checkContract(t, err)
	if len(raw) > 64<<10 || len(c.native.rows) > 2 {
		t.Fatalf("history grew native selection metadata: header=%d outcome-cache=%d", len(raw), len(c.native.rows))
	}
	if c.manifest.HistoryRoot != "" {
		t.Fatal("native current model retained a custom history root")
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
	_, err = c.readMetadata("attempt", digest([]byte("history-source")), &attempt)
	checkContract(t, err)
	for _, operation := range []string{"history-source", "history-operation-000", "history-operation-099"} {
		request := attempt.Request
		request.Operation = operation
		replay, err := c.Begin(t.Context(), request)
		checkContract(t, err)
		if replay.Store != nil || replay.Completed == nil || replay.Completed.Operation != operation {
			t.Fatal("known outcome did not replay through native retained history", operation)
		}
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
