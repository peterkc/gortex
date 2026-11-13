//go:build darwin || linux

package store_pebble

import (
	"errors"
	"fmt"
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
			m.changed("witness/" + witness.Operation)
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
		m.changed("witness/" + witness.Operation)
		entry := journalFixture("counter")
		entry.LastProgress = int64(i + 3)
		return nativeCatalogPut(m, nativeCatalogKey("cleanup", entry.CleanupID), entry)
	}))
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
	lease := prepared.(*preparedBasePublication).candidate.attempt.baseline.Load()
	if c.pointer.Active == baseline || c.pointer.Previous == baseline {
		t.Fatal("baseline did not fall outside the two ordinary versions")
	}
	if lease == nil || lease.snapshot == nil {
		t.Fatal("live request lost its native baseline")
	}
	checkContract(t, prepared.Publish(t.Context(), 10))
	if lease.snapshot != nil || prepared.(*preparedBasePublication).candidate.attempt.baseline.Load() != nil {
		t.Fatal("finished request retained its native baseline")
	}
}
func TestHistoryReaderPinRetainsOldRoot(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "pin-history", "base"), "Base")
	publishBuild(t, c, b, changesFor(b.Version))
	pin := mustPin(t, c)
	for i := range 3 {
		entry := journalFixture("pin")
		entry.LastProgress = int64(i)
		checkContract(t, c.UpsertCleanupEntry(t.Context(), entry))
	}
	if got := pin.Reader.GetNode("R:a"); got == nil || got.Name != "Base" {
		t.Fatal("metadata changes lost the actual payload pin", got)
	}
	if err := c.Close(); !errors.Is(err, storage.ErrPayloadGenerationInUse) {
		t.Fatal("owner closed an admitted external payload pin", err)
	}
	checkContract(t, pin.Release())
	checkContract(t, c.Close())
}
