//go:build darwin || linux

package store_pebble

import (
	"errors"
	"github.com/zzet/gortex/internal/storage"
	"testing"
)

func TestFailedAttemptListsFailedAndRefusesBuildingStateCAS(t *testing.T) {
	c := newCatalog(t)
	id, _ := copyDestination(t, c, "failed-attempt")
	c.generations[id].attempt.state.Store(failed)
	rows, err := c.ListViewGenerations(t.Context(), storage.ViewGenerationFilter{})
	checkContract(t, err)
	if len(rows) != 1 || rows[0].State != storage.ViewGenerationFailed {
		t.Fatal(rows)
	}
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.SetViewGenerationState(t.Context(), id, storage.ViewGenerationFailed, storage.ViewGenerationBuilding); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestGenerationLocatorWithoutLabelRemainsReadyForStateCAS(t *testing.T) {
	c := newCatalog(t)
	id, _ := copyDestination(t, c, "ready-without-label")
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 20))
	checkContract(t, c.changeRecords(t.Context(), "fixture remove label", func(m *catalogManifest) error { delete(m.Records, nativeGenerationKey(id)); return nil }))
	g, found, err := c.GetViewGeneration(t.Context(), id)
	checkContract(t, err)
	if !found || g.State != storage.ViewGenerationReady {
		t.Fatal(g, found)
	}
	checkContract(t, c.SetViewGenerationState(t.Context(), id, storage.ViewGenerationSuperseded, storage.ViewGenerationReady))
}
func TestMissingGraphFilterExcludesEmptyGraphIdentity(t *testing.T) {
	c := newCatalog(t)
	r := fullPayloadRequest()
	r.GraphID = ""
	_, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), r)
	checkContract(t, err)
	rows, err := c.ListViewGenerations(t.Context(), storage.ViewGenerationFilter{MissingGraph: true})
	checkContract(t, err)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
}
func TestUnpublishedGraphDeleteWithZeroGenerationEmitsNoNotice(t *testing.T) {
	c := newCatalog(t)
	_, _, g := nativeCatalogFixture(t, c)
	if g.ActiveGenerationID != 0 {
		t.Fatal("fixture has active generation")
	}
	var notices []storage.GenerationReferenceRelease
	storage.OnGenerationReferencesReleased(func(n storage.GenerationReferenceRelease) { notices = append(notices, n) })
	t.Cleanup(func() { storage.OnGenerationReferencesReleased(nil) })
	checkContract(t, c.DeleteUnpublishedDedicatedGraph(t.Context(), g))
	if len(notices) != 0 {
		t.Fatal(notices)
	}
}
