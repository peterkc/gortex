//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestPhysicalPublicationsFromOneManifestBothComplete(t *testing.T) {
	c := newCatalog(t)
	seedRequest := requestFor(c, "routed-seed", "seed")
	seedRequest.Expected.Records["tracked"] = recordGuard{}
	seed := startBuild(t, c, seedRequest, "Seed")
	changes := changesFor(seed.Version)
	changes.Records["tracked"] = catalogRecord{Revision: 1, Fingerprint: "first", Value: json.RawMessage(`{"tracked":true}`)}
	publishBuild(t, c, seed, changes)
	a := startBuild(t, c, requestFor(c, "physical-A", "A"), "A")
	bReq := requestFor(c, "physical-B", "B")
	// A physical publish changes no such record and therefore needs no claim
	// on it, even when its private attempt captured an unrelated expectation.
	bReq.Expected.Records["tracked"] = recordGuard{Revision: 99, Fingerprint: "unrelated"}
	b := startBuild(t, c, bReq, "B")
	versions, routes, records := maps.Clone(c.manifest.Versions), maps.Clone(c.manifest.Routes), maps.Clone(c.manifest.Records)
	if a.attempt.record.Request.Expected.Manifest != b.attempt.record.Request.Expected.Manifest {
		t.Fatal("fixture did not begin at one manifest")
	}
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), a.attempt.record.Generation, 1))
	first := c.pointer
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), b.attempt.record.Generation, 2))
	if c.pointer.Active == first.Active || c.pointer.Previous != first.Active || c.manifest.Epoch != 3 {
		t.Fatal("second physical publication did not extend current catalog")
	}
	if !reflect.DeepEqual(versions, c.manifest.Versions) || !reflect.DeepEqual(routes, c.manifest.Routes) || !reflect.DeepEqual(records, c.manifest.Records) {
		t.Fatal("physical publication changed selected state")
	}
	for _, build := range []*baseBuild{a, b} {
		id := build.attempt.record.Generation
		if c.manifest.SealedGenerations[id].Generation != id || c.primary.AtGenerationStore(id).GetNode("R:a").Name != build.Version.Version {
			t.Fatal("physical publication lost its native payload", id)
		}
	}
	if mustPin(t, c).Reader.GetNode("R:a").Name != "Seed" {
		t.Fatal("physical publication displaced routed reader")
	}
}

func TestPreparedPhysicalPublicationNeedsNoBeginManifestFile(t *testing.T) {
	c := newCatalog(t)
	seed := startBuild(t, c, requestFor(c, "physical-prepare-seed", "seed"), "Seed")
	publishBuild(t, c, seed, changesFor(seed.Version))
	a := startBuild(t, c, requestFor(c, "prepared-physical-A", "A"), "A")
	b := startBuild(t, c, requestFor(c, "prepared-physical-B", "B"), "B")
	candidate := sealBuild(t, c, b)
	p, err := c.prepare(t.Context(), candidate, publicationChanges{Routes: map[string]versionRef{}, Records: map[string]catalogRecord{}}, physicalPublication)
	checkContract(t, err)
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), a.attempt.record.Generation, 1))
	// Old manifest bytes are not a physical build's publication authority.
	if _, err := os.Lstat(filepath.Join(c.root, "catalog", b.attempt.record.Request.Expected.Manifest+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("physical publication retained obsolete begin-manifest file", err)
	}
	checkContract(t, p.Publish(t.Context(), 2))
	if c.manifest.SealedGenerations[b.attempt.record.Generation] != candidate.reference {
		t.Fatal("prepared physical publication did not complete")
	}
}

func TestPhysicalPublicationKeepsOwnFenceAndSealConflictRefusals(t *testing.T) {
	for _, conflict := range []string{"cleanup-fence", "own-sealed-entry"} {
		t.Run(conflict, func(t *testing.T) {
			c := newCatalog(t)
			a := startBuild(t, c, requestFor(c, "conflict-A", "A"), "A")
			b := startBuild(t, c, requestFor(c, "conflict-B", "B"), "B")
			candidate := sealBuild(t, c, b)
			p, err := c.prepare(t.Context(), candidate, publicationChanges{Routes: map[string]versionRef{}, Records: map[string]catalogRecord{}}, physicalPublication)
			checkContract(t, err)
			checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), a.attempt.record.Generation, 1))
			if conflict == "cleanup-fence" {
				c.manifest.CleanupFences[candidate.reference.Version.key()] = "retiring-owner"
			} else {
				c.manifest.SealedGenerations[candidate.reference.Generation] = candidate.reference
			}
			before := catalogState(t, c)
			if err := p.Publish(t.Context(), 2); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal("physical publication ignored own conflict", err)
			}
			if before != catalogState(t, c) {
				t.Fatal("conflicted publication changed state")
			}
		})
	}
}

func TestPhysicalPreparationRefusesSelectedStateChanges(t *testing.T) {
	c := newCatalog(t)
	seed := startBuild(t, c, requestFor(c, "physical-changes-seed", "seed"), "Seed")
	publishBuild(t, c, seed, changesFor(seed.Version))
	req := requestFor(c, "physical-changes", "B")
	req.Expected.Records["record"] = recordGuard{}
	b := startBuild(t, c, req, "B")
	candidate := sealBuild(t, c, b)
	for name, changes := range map[string]publicationChanges{
		"route":  {Routes: map[string]versionRef{"route": seed.Version}, Records: map[string]catalogRecord{}},
		"record": {Routes: map[string]versionRef{}, Records: map[string]catalogRecord{"record": {Revision: 1, Fingerprint: "changed", Value: json.RawMessage(`{}`)}}},
	} {
		t.Run(name, func(t *testing.T) {
			before := catalogState(t, c)
			p, err := c.prepare(t.Context(), candidate, changes, physicalPublication)
			if !errors.Is(err, storage.ErrCatalogInvalidValue) || p != nil || before != catalogState(t, c) {
				t.Fatal("physical preparation accepted selected-state mutation", err)
			}
		})
	}
}

func TestSealedUnpublishedPayloadCanElectNewBuildLeader(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "sealed-flight", "B"), "B")
	id := b.attempt.record.Generation
	first, owns, ready, err := c.primary.JoinPayloadBuildFlightHandle(t.Context(), id, false)
	checkContract(t, err)
	if first == nil || !owns || ready {
		t.Fatal("missing first leader")
	}
	first.Complete(nil)
	sealBuild(t, c, b)
	next, owns, ready, err := c.primary.JoinPayloadBuildFlightHandle(t.Context(), id, true)
	checkContract(t, err)
	if next == nil || !owns || ready {
		t.Fatal("unpublished sealed work could not elect leader")
	}
	next.Complete(nil)
	checkContract(t, next.Wait(t.Context()))
	if err := b.Store.(*store).AddBatchChecked([]*graph.Node{node("R:late", "Late", "R/late.go", "R", "go", graph.KindFunction)}, nil); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal("new flight reopened payload writes", err)
	}
}

func TestPhysicalDigestRefusesSelectedOperationReplay(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "physical-digest", "B"), "B")
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), b.attempt.record.Generation, 1))
	witness := c.manifest.Operations[b.Operation]
	if witness.PublicationDigest != digest([]byte(`physical:{"routes":{},"records":{}}`)) {
		t.Fatal("physical publication lost distinct digest")
	}
	selected, err := c.Prepare(t.Context(), b.attempt.result, publicationChanges{Routes: map[string]versionRef{}, Records: map[string]catalogRecord{}})
	checkContract(t, err)
	before := catalogState(t, c)
	if err := selected.Publish(t.Context(), 2); err == nil || !strings.Contains(err.Error(), "different publication inputs") || before != catalogState(t, c) {
		t.Fatal("physical operation replayed as selected publication", err)
	}
}
