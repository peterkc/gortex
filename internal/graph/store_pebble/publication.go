package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

type publicationChanges struct {
	Routes  map[string]versionRef    `json:"routes"`
	Records map[string]catalogRecord `json:"records"`
}

type publicationTarget uint8

const (
	selectedPublication publicationTarget = iota
	physicalPublication
)

// preparedBasePublication owns no permission. Publish rechecks every claim and
// guard under the exclusion immediately before installing its one pointer.
type preparedBasePublication struct {
	owner     *catalog
	candidate *sealedBase
	changes   publicationChanges
	witness   operationWitness

	inputWitness *storage.PayloadInputWitness
	target       publicationTarget
}

var _ storage.PreparedPayloadPublication = (*preparedBasePublication)(nil)

func (c *catalog) Prepare(ctx context.Context, candidate *sealedBase, changes publicationChanges) (storage.PreparedPayloadPublication, error) {
	return c.prepare(ctx, candidate, changes, selectedPublication)
}

func (c *catalog) prepare(ctx context.Context, candidate *sealedBase, changes publicationChanges, target publicationTarget) (storage.PreparedPayloadPublication, error) {
	if err := contextError(ctx, "prepare", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if err := c.check("prepare"); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if candidate == nil || candidate.owner != c || candidate.attempt == nil || candidate.attempt.state.Load() != sealed || candidate.attempt.result != candidate {
		c.mu.Unlock()
		return nil, fail(staleOwner, "prepare", versionRef{}, storage.ErrPayloadGenerationIncomplete)
	}
	if changes.Routes == nil || changes.Records == nil || target == physicalPublication && (len(changes.Routes) != 0 || len(changes.Records) != 0) {
		c.mu.Unlock()
		return nil, fail(invalidInput, "prepare", candidate.reference.Version, storage.ErrCatalogInvalidValue)
	}
	manifest := cloneManifest(c.manifest)
	manifest.GenerationHighWater = c.generationHighWater
	c.mu.Unlock()
	b := candidate.attempt
	changes = publicationChanges{Routes: maps.Clone(changes.Routes), Records: maps.Clone(changes.Records)}
	for key, record := range changes.Records {
		guard, ok := b.record.Request.Expected.Records[key]
		if strings.HasPrefix(key, nativeCatalogPrefix) {
			return nil, nativeCatalogInvalid("native catalog records require a catalog transition")
		}
		if !ok || record.Revision != guard.Revision+1 || record.Fingerprint == "" || !json.Valid(record.Value) {
			return nil, fail(invalidInput, "prepare", candidate.reference.Version, errors.New("each changed record needs its exact expected revision and a desired fingerprint/value"))
		}
		// Marshal detaches, compacts and HTML-escapes RawMessage exactly as the
		// immutable manifest writer does, so disk and in-memory guards agree.
		canonical, err := json.Marshal(record.Value)
		if err != nil {
			return nil, fail(invalidInput, "prepare", candidate.reference.Version, err)
		}
		record.Value = canonical
		changes.Records[key] = record
		manifest.Records[key] = record
	}
	// Changes are a route delta, not permission to withdraw another view.
	maps.Copy(manifest.Routes, changes.Routes)
	if target == selectedPublication {
		for key, reference := range manifest.Versions {
			v := candidate.reference.Version
			if reference.Version.Repository == v.Repository && reference.Version.View == v.View {
				delete(manifest.Versions, key)
			}
		}
		manifest.Versions[candidate.reference.Version.key()] = candidate.reference
	}
	manifest.SealedGenerations[candidate.reference.Generation] = candidate.reference
	manifest.Epoch++
	manifest.Predecessor = b.record.Request.Expected.Manifest
	versions := make(map[string]versionRef, len(manifest.Versions))
	for key, reference := range manifest.Versions {
		versions[key] = reference.Version
	}
	changesRaw, err := json.Marshal(changes)
	if err != nil {
		return nil, fail(invalidInput, "prepare", candidate.reference.Version, err)
	}
	if target == physicalPublication {
		changesRaw = append([]byte("physical:"), changesRaw...)
	}
	witness := operationWitness{AdapterPublication: target == physicalPublication, Operation: b.record.Request.Operation, InputDigest: b.record.InputDigest, PublicationDigest: digest(changesRaw), Epoch: manifest.Epoch, Versions: versions, Predecessor: manifest.Predecessor}
	retainOperationWitness(&manifest, witness)
	if err = validateManifest(manifest); err != nil {
		return nil, err
	}
	// Payload parsing/hashing happens before the publication exclusion, never
	// while serializing a catalog commit or blocking another pin selection.
	for _, reference := range manifest.Versions {
		if err = c.validateSeal(reference); err != nil {
			return nil, err
		}
	}
	return &preparedBasePublication{owner: c, candidate: candidate, changes: changes, witness: witness, target: target}, nil
}
func (p *preparedBasePublication) Publish(ctx context.Context, publishedAt int64) error {
	if err := contextError(ctx, "publish", p.candidate.reference.Version); err != nil {
		return err
	}
	if publishedAt < 0 {
		return fail(invalidInput, "publish", p.candidate.reference.Version, storage.ErrCatalogInvalidValue)
	}
	c, b := p.owner, p.candidate.attempt
	witness := p.witness
	expected := b.record.Request.Expected
	c.mu.Lock()
	if err := c.check("publish"); err != nil {
		c.mu.Unlock()
		return err
	}
	if prior, ok := c.manifest.Operations[witness.Operation]; ok {
		c.mu.Unlock()
		if prior.InputDigest != witness.InputDigest || prior.PublicationDigest != witness.PublicationDigest {
			return fail(invalidInput, "publish", p.candidate.reference.Version, errors.New("operation ID has different publication inputs"))
		}
		return nil
	}
	snapshot := cloneManifest(c.manifest)
	sameManifest := c.pointer.Active == expected.Manifest
	var releaseBaseline func()
	if p.target == selectedPublication && !sameManifest && expected.Manifest != "" {
		c.pinHistoryRoot(expected.Manifest)
		held := true
		releaseBaseline = func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if held {
				c.releaseHistoryRoot(expected.Manifest)
				held = false
			}
		}
		defer releaseBaseline()
	}
	c.mu.Unlock()
	// An already-attached candidate is a stale publication, not authority to
	// load a forged proof header that aliases its generation.
	if snapshot.SealedGenerations[p.candidate.reference.Generation].Generation != 0 {
		return fail(staleGuard, "publish", p.candidate.reference.Version, storage.ErrCatalogStaleGuard)
	}
	baseline := snapshot
	if p.target == selectedPublication && !sameManifest {
		baseline = emptyManifest()
		if expected.Manifest != "" {
			raw, err := c.readCatalogManifest(filepath.Join(c.root, "catalog", expected.Manifest+".json"), &baseline)
			if err != nil {
				return fail(corruptPayload, "publish guard", p.candidate.reference.Version, err)
			}
			if digest(raw) != expected.Manifest {
				return fail(corruptPayload, "publish guard", p.candidate.reference.Version, errors.New("expected manifest digest mismatch"))
			}
		}
		for key, reference := range snapshot.Attachments {
			if _, old := baseline.Attachments[key]; !old {
				if _, err := c.loadAttachmentProof(reference); err != nil {
					return err
				}
			}
		}
	}
	// The complete baseline is now local; no later step rereads its pages.
	if releaseBaseline != nil {
		releaseBaseline()
	}
	c.identity.writeMu.Lock()
	defer c.identity.writeMu.Unlock()
	// A completed operation wins before mutable input validation. The owner
	// gate serializes all publications; Recover must finish before this check.
	c.mu.Lock()
	if err := c.check("publish"); err != nil {
		c.mu.Unlock()
		return err
	}
	if prior, ok := c.manifest.Operations[witness.Operation]; ok {
		c.mu.Unlock()
		if prior.InputDigest != witness.InputDigest || prior.PublicationDigest != witness.PublicationDigest {
			return fail(invalidInput, "publish", p.candidate.reference.Version, errors.New("operation ID has different publication inputs"))
		}
		return nil
	}
	c.mu.Unlock()
	if err := b.payload.validatePayloadWitness(ctx, p.inputWitness); err != nil {
		return err
	}
	if err := b.payload.readContext(ctx, func(r baseRows) error {
		return b.payload.validateEffectiveProducers(r, b.record.Request.Inputs.RequiredProducers)
	}); err != nil {
		return err
	}
	if err := b.payload.validateContractWitnesses(ctx, b.record.Request.Inputs.ContractWitnesses); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("publish"); err != nil {
		return err
	}
	if err := c.checkClaim(b); err != nil {
		return err
	}
	if b.state.Load() != sealed || c.builds[witness.Operation] != b {
		return fail(staleOwner, "publish", p.candidate.reference.Version, storage.ErrPayloadGenerationSealed)
	}
	if p.target == selectedPublication {
		if c.pointer.Active != expected.Manifest && !c.onlyAddedAttachments(baseline, c.manifest) {
			return fail(staleGuard, "publish", p.candidate.reference.Version, storage.ErrCatalogStaleGuard)
		}
		// The closed comparison relaxes only the selected publication's manifest
		// guard. Its record revisions/fingerprints still use current state.
		expected.Manifest = c.pointer.Active
		if err := c.checkGuard(expected); err != nil {
			return err
		}
	}
	// Physical publication changes only its own sealed locator and operation.
	// Its claim, state, inputs, witnesses and fence remain effect-time guards.
	if err := c.checkInputs(b.record.Request.Inputs); err != nil {
		return err
	}
	if c.manifest.SealedGenerations[p.candidate.reference.Generation].Generation != 0 || c.manifest.CleanupFences[p.candidate.reference.Version.key()] != "" {
		return fail(staleGuard, "publish", p.candidate.reference.Version, storage.ErrCatalogStaleGuard)
	}
	manifest := cloneManifest(c.manifest)
	maps.Copy(manifest.Routes, p.changes.Routes)
	maps.Copy(manifest.Records, p.changes.Records)
	if p.target == selectedPublication {
		for key, reference := range manifest.Versions {
			version := p.candidate.reference.Version
			if reference.Version.Repository == version.Repository && reference.Version.View == version.View {
				delete(manifest.Versions, key)
			}
		}
		manifest.Versions[p.candidate.reference.Version.key()] = p.candidate.reference
	}
	manifest.SealedGenerations[p.candidate.reference.Generation] = p.candidate.reference
	manifest.GenerationHighWater = c.generationHighWater
	if err := recordNativeGenerationPublication(&manifest, b, publishedAt); err != nil {
		return err
	}
	manifest.Epoch = c.manifest.Epoch + 1
	manifest.Predecessor = c.pointer.Active
	witness.Epoch, witness.Predecessor, witness.PublishedAt = manifest.Epoch, manifest.Predecessor, publishedAt
	witness.Versions = make(map[string]versionRef, len(manifest.Versions))
	for key, reference := range manifest.Versions {
		witness.Versions[key] = reference.Version
	}
	retainOperationWitness(&manifest, witness)
	if err := validateManifest(manifest); err != nil {
		return err
	}
	if err := contextError(ctx, "publish", p.candidate.reference.Version); err != nil {
		return err
	}
	return c.commitManifest(ctx, manifest, witness, p.candidate.reference.Version)
}

// commitManifest requires c.mu and a fully validated guarded manifest.
func (c *catalog) commitManifest(ctx context.Context, manifest catalogManifest, witness operationWitness, version versionRef) error {
	// Step 3. Only the durable boundary packs the immutable root and pages;
	// callers and validation retain the complete logical catalog shape.
	raw, pages, encoding, err := marshalCatalogHistoryCached(manifest, c.history.encoding)
	if err != nil {
		return err
	}
	token, err := randomToken()
	if err != nil {
		return fail(ioFailure, "publish", version, err)
	}
	name := ".manifest-" + token
	catalogDir := filepath.Join(c.root, "catalog")
	if err = c.writeCatalogManifestObjects(name, raw, pages); err != nil {
		return err
	}
	var wire catalogManifest
	written, err := readJSON(filepath.Join(catalogDir, name), &wire)
	if err != nil {
		return fail(corruptPayload, "publish", version, err)
	}
	if !bytes.Equal(written, raw) {
		return fail(corruptPayload, "publish", version, errors.New("written manifest differs from validated root"))
	}
	manifestDigest := digest(raw)
	if err = os.Rename(filepath.Join(catalogDir, name), filepath.Join(catalogDir, manifestDigest+".json")); err != nil {
		return fail(ioFailure, "publish", version, err)
	}
	c.rememberHistoryFile(manifestDigest + ".json")
	if err = c.point("manifest_rename"); err != nil {
		return err
	}
	if err = syncDirectory(catalogDir); err != nil {
		return fail(ioFailure, "publish", version, err)
	}
	if err = c.point("catalog_dir_sync"); err != nil {
		return err
	}
	// Step 4. Replace is visibility commit; parent sync precedes admission/ack.
	pointer := currentPointer{Format: catalogFormat, Active: manifestDigest, Previous: manifest.Predecessor, Witness: witness}
	pointer.Checksum = pointerChecksum(pointer)
	pointerRaw, err := json.Marshal(pointer)
	if err != nil {
		return fail(invalidInput, "publish", version, err)
	}
	pointerName := ".pointer-" + token
	if err = c.writeObject(c.root, pointerName, pointerRaw, "pointer_write", "pointer_sync"); err != nil {
		return err
	}
	if err = contextError(ctx, "publish", version); err != nil {
		return err
	}
	// Even an OS error from replace can be ambiguous. No rollback or implicit retry.
	c.uncertain = true
	if err = os.Rename(filepath.Join(c.root, pointerName), filepath.Join(c.root, "current")); err != nil {
		return fail(indeterminate, "publish", version, err)
	}
	if err = c.point("pointer_replace"); err != nil {
		return fail(indeterminate, "publish", version, err)
	}
	if err = syncDirectory(c.root); err != nil {
		return fail(indeterminate, "publish", version, err)
	}
	if err = c.point("pointer_parent_sync"); err != nil {
		return fail(indeterminate, "publish", version, err)
	}
	// Step 5. The deferred exclusion release admits E1. E0 mappings stay pinned.
	c.pointer, c.manifest, c.uncertain = pointer, manifest, false
	pageSet := make(map[string]bool, len(pages))
	for key := range pages {
		pageSet[key] = true
	}
	c.installHistorySnapshot(manifestDigest, &catalogHistorySnapshot{pages: pageSet, encoding: encoding}, false)
	c.installContractHistory()
	c.installGenerationRecords()
	if err := c.collectCatalogHistory(); err != nil {
		c.uncertain = true
		return fail(indeterminate, "collect committed catalog history", version, err)
	}
	return nil
}
func (c *catalog) Operation(ctx context.Context, operation string) (*operationWitness, error) {
	if err := contextError(ctx, "operation", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("operation"); err != nil {
		return nil, err
	}
	witness, ok := c.manifest.Operations[operation]
	if !ok {
		return nil, fail(invalidInput, "operation", versionRef{}, storage.ErrCatalogNotFound)
	}
	return cloneWitness(witness), nil
}

type pinnedBase struct {
	Capabilities []string
	Witness      operationWitness
	Reader       graph.Reader
	Version      versionRef
	Epoch        uint64
	Manifest     string
	owner        *catalog
	seal         string
	released     bool
}

func (c *catalog) Open(ctx context.Context, route string) (*pinnedBase, error) {
	if err := contextError(ctx, "open pin", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if err := c.check("open pin"); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	version, found := c.manifest.Routes[route]
	if !found {
		c.mu.Unlock()
		return nil, fail(corruptPayload, "open pin", versionRef{}, storage.ErrCatalogNotFound)
	}
	reference := c.manifest.Versions[version.key()]
	pin := &pinnedBase{Capabilities: []string{"graph"}, Witness: *cloneWitness(c.pointer.Witness), Version: version, Epoch: c.manifest.Epoch, Manifest: c.pointer.Active, owner: c, seal: reference.Seal}
	c.pins[reference.Seal]++
	c.pinHistoryRoot(pin.Manifest)
	c.mu.Unlock()
	// The resource pin closes select-before-pin. Bulk validation/mapping does
	// not hold the publication exclusion, and Close must now refuse this pin.
	payload, err := c.mapGeneration(reference)
	if err != nil {
		return nil, errors.Join(fail(corruptPayload, "open pin", version, err), pin.Release())
	}
	pin.Reader = payload
	return pin, nil
}
func (p *pinnedBase) Release() error {
	p.owner.mu.Lock()
	defer p.owner.mu.Unlock()
	if p.released {
		return nil
	}
	p.released = true
	p.owner.pins[p.seal]--
	p.owner.releaseHistoryRoot(p.Manifest)
	return nil
}
