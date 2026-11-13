package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// The manifest keeps only identity and a content key. The immutable object owns
// the full work batch, witnesses and acknowledgment tokens.
type attachmentProofFlight struct {
	done   chan struct{}
	record contractAttachmentRecord
	err    error
}

type attachmentProofObject struct {
	Format int                      `json:"format"`
	Record contractAttachmentRecord `json:"record"`
}

func attachmentReference(record contractAttachmentRecord) contractAttachmentRecord {
	record.Witnesses, record.Work = nil, nil
	record.Attachment.CompletedTokens = nil
	return record
}

func attachmentReferences(records map[string]contractAttachmentRecord) map[string]contractAttachmentRecord {
	references := make(map[string]contractAttachmentRecord, len(records))
	for key, record := range records {
		references[key] = attachmentReference(record)
	}
	return references
}

func validateAttachmentHeader(reference contractAttachmentRecord) error {
	if !validDigest(reference.ProofDigest) {
		return fail(corruptPayload, "attachment proof", versionRef{}, errors.New("invalid attachment proof locator"))
	}
	if !reflect.DeepEqual(reference, attachmentReference(reference)) || len(reference.InputKeys) == 0 || reference.SourceKeys == nil || reference.SourceGenerations == nil {
		return fail(corruptPayload, "attachment proof", versionRef{}, errors.New("invalid attachment proof header"))
	}
	for _, keys := range [][]string{reference.InputKeys, reference.SourceKeys} {
		for i, key := range keys {
			if key == "" || i > 0 && keys[i-1] >= key {
				return invalid("invalid attachment proof index summary")
			}
		}
	}
	for i, id := range reference.SourceGenerations {
		if id <= 0 || i > 0 && reference.SourceGenerations[i-1] >= id {
			return invalid("invalid attachment proof generation summary")
		}
	}
	return nil
}
func (c *catalog) readCatalogManifest(path string, manifest *catalogManifest) ([]byte, error) {
	raw, _, err := c.readCatalogManifestSnapshot(path, manifest)
	return raw, err
}
func (c *catalog) readCatalogManifestSnapshot(path string, manifest *catalogManifest) ([]byte, *catalogHistorySnapshot, error) {
	relative, err := filepath.Rel(c.root, path)
	if err != nil {
		return nil, nil, err
	}
	path, err = c.ownedPath(relative)
	if err != nil {
		return nil, nil, err
	}
	var wire catalogManifest
	raw, err := readJSON(path, &wire)
	expected := strings.TrimSuffix(filepath.Base(path), ".json")
	if validDigest(expected) && raw != nil && digest(raw) != expected {
		return raw, nil, fail(corruptPayload, "history manifest", versionRef{}, &damagedObject{errors.New("manifest digest mismatch")})
	}
	if err != nil {
		return raw, nil, err
	}
	*manifest = wire
	snapshot := &catalogHistorySnapshot{pages: map[string]bool{}, encoding: newHistoryEncoding()}
	if wire.HistoryRoot != "" {
		if manifest.Format != catalogFormat {
			return raw, nil, fail(unsupported, "history manifest", versionRef{}, errors.New("unsupported catalog format"))
		}
		snapshot, err = c.loadCatalogHistory(manifest, wire.HistoryRoot)
		if err != nil {
			return raw, nil, err
		}
		manifest.HistoryRoot = ""
	}
	for _, reference := range manifest.Attachments {
		if err := validateAttachmentHeader(reference); err != nil {
			return raw, nil, err
		}
	}
	return raw, snapshot, nil
}
func (c *catalog) rememberAttachmentProof(record contractAttachmentRecord) {
	c.proofMu.Lock()
	defer c.proofMu.Unlock()
	if c.verifiedProofs == nil {
		c.verifiedProofs = make(map[string]contractAttachmentRecord)
	}
	c.verifiedProofs[record.ProofDigest] = attachmentReference(record)
}
func (c *catalog) attachmentProofVerified(reference contractAttachmentRecord) bool {
	c.proofMu.Lock()
	defer c.proofMu.Unlock()
	header, ok := c.verifiedProofs[reference.ProofDigest]
	return ok && reflect.DeepEqual(reference, header)
}
func (c *catalog) loadAttachmentProof(reference contractAttachmentRecord) (contractAttachmentRecord, error) {
	key := reference.ProofDigest
	if !validDigest(key) {
		return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("invalid attachment proof locator"))
	}
	c.proofMu.Lock()
	if record, ok := c.attachmentProofs[key]; ok {
		c.proofMu.Unlock()
		if !reflect.DeepEqual(reference, attachmentReference(record)) {
			return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("attachment proof header mismatch"))
		}
		c.rememberAttachmentProof(record)
		return record, nil
	}
	if flight := c.proofFlights[key]; flight != nil {
		c.proofMu.Unlock()
		<-flight.done
		if flight.err == nil && !reflect.DeepEqual(reference, attachmentReference(flight.record)) {
			return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("attachment proof header mismatch"))
		}
		if flight.err == nil {
			c.rememberAttachmentProof(flight.record)
		}
		return flight.record, flight.err
	}
	verified := c.verifiedProofs[key]
	flight := &attachmentProofFlight{done: make(chan struct{})}
	if c.proofFlights == nil {
		c.proofFlights = make(map[string]*attachmentProofFlight)
	}
	c.proofFlights[key] = flight
	c.proofMu.Unlock()
	// Only this digest's readers wait. No cache mutex spans file I/O, and seal
	// validation and publication selection remain independent.
	var object attachmentProofObject
	raw, err := c.readMetadata("proof", key, &object)
	var record contractAttachmentRecord
	if err == nil {
		record, err = decodedAttachmentProof(raw, object, key, verified.ProofDigest == key)
	} else {
		err = fail(corruptPayload, "attachment proof", versionRef{}, err)
	}
	if err == nil && !reflect.DeepEqual(reference, attachmentReference(record)) {
		record = contractAttachmentRecord{}
		err = fail(corruptPayload, "attachment proof", versionRef{}, errors.New("attachment proof header mismatch"))
	}
	c.proofMu.Lock()
	if err == nil {
		// A body is bounded by the existing per-object 64 MiB limit. Keeping
		// only the latest read prevents lifetime growth with publication count.
		c.attachmentProofs = map[string]contractAttachmentRecord{key: record}
		if c.verifiedProofs == nil {
			c.verifiedProofs = make(map[string]contractAttachmentRecord)
		}
		c.verifiedProofs[key] = attachmentReference(record)
	}
	flight.record, flight.err = record, err
	delete(c.proofFlights, key)
	close(flight.done)
	c.proofMu.Unlock()
	return record, err
}

func readAttachmentProofFile(path, key string) (contractAttachmentRecord, error) {
	return readAttachmentProof(path, key, false)
}

// Every disk read authenticates its bytes. A verified digest needs no repeated
// semantic pass. The caller still compares its exact compact header.
func readAttachmentProof(path, key string, verified bool) (contractAttachmentRecord, error) {
	var object attachmentProofObject
	raw, err := readJSON(path, &object)
	if err != nil {
		return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, err)
	}
	if digest(raw) != key {
		return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("attachment proof digest mismatch"))
	}
	if object.Format != catalogFormat || object.Record.ProofDigest != "" {
		return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("invalid attachment proof format"))
	}
	object.Record.ProofDigest = key
	if !verified {
		if err := validateAttachmentProof(object.Record); err != nil {
			return contractAttachmentRecord{}, err
		}
	}
	return object.Record, nil
}

func decodedAttachmentProof(raw []byte, object attachmentProofObject, key string, verified bool) (contractAttachmentRecord, error) {
	if digest(raw) != key {
		return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("attachment proof digest mismatch"))
	}
	if object.Format != catalogFormat || object.Record.ProofDigest != "" {
		return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("invalid attachment proof format"))
	}
	object.Record.ProofDigest = key
	if !verified {
		if err := validateAttachmentProof(object.Record); err != nil {
			return contractAttachmentRecord{}, err
		}
	}
	return object.Record, nil
}

// The selecting batch owns these bytes. No body enters the current read model.
func (c *catalog) prepareAttachmentProof(record contractAttachmentRecord) (contractAttachmentRecord, []byte, error) {
	record = summarizeAttachment(record)
	object := attachmentProofObject{Format: catalogFormat, Record: record}
	raw, err := json.Marshal(object)
	if err != nil {
		return contractAttachmentRecord{}, nil, err
	}
	if len(raw) > maxCatalogBytes {
		return contractAttachmentRecord{}, nil, fail(resourceCap, "attachment proof", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
	}
	key := digest(raw)
	record, err = decodedAttachmentProof(raw, object, key, false)
	if err != nil {
		return contractAttachmentRecord{}, nil, err
	}
	existing, err := c.native.auxiliary("a/proof/" + key)
	if err == nil {
		if !bytes.Equal(existing, raw) {
			return contractAttachmentRecord{}, nil, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("attachment proof digest mismatch"))
		}
		raw = nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return contractAttachmentRecord{}, nil, err
	}
	return record, raw, nil
}

// Standalone immutable-object creation is used by private corruption fixtures.
// Domain publication stages the same body in its selecting batch instead.
func (c *catalog) writeAttachmentProof(record contractAttachmentRecord) (contractAttachmentRecord, error) {
	prepared, raw, err := c.prepareAttachmentProof(record)
	if err != nil {
		return contractAttachmentRecord{}, err
	}
	if raw != nil {
		err = c.writeMetadata(context.Background(), []catalogPebbleChange{{Key: "a/proof/" + prepared.ProofDigest, Value: raw}})
	}
	if err == nil {
		c.rememberAttachmentProof(prepared)
	}
	return prepared, err
}
