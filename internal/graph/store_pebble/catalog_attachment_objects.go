package store_pebble

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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

func marshalCatalogManifest(manifest catalogManifest) ([]byte, error) {
	manifest.Attachments = attachmentReferences(manifest.Attachments)
	return json.Marshal(manifest)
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
	relative, err := filepath.Rel(c.root, path)
	if err != nil {
		return nil, err
	}
	path, err = c.ownedPath(relative)
	if err != nil {
		return nil, err
	}
	var wire catalogManifest
	raw, err := readJSON(path, &wire)
	if err != nil {
		return raw, err
	}
	*manifest = wire
	if wire.HistoryRoot != "" {
		if manifest.Format != catalogFormat {
			return raw, fail(unsupported, "history manifest", versionRef{}, errors.New("unsupported catalog format"))
		}
		if err := c.loadCatalogHistory(manifest, wire.HistoryRoot); err != nil {
			return raw, err
		}
		// Live catalog users keep the complete logical map shape; only disk
		// roots carry this locator.
		manifest.HistoryRoot = ""
	}
	for _, reference := range manifest.Attachments {
		if err := validateAttachmentHeader(reference); err != nil {
			return raw, err
		}
	}
	return raw, nil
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
	path, err := c.ownedPath(filepath.Join("catalog", key+".proof"))
	var record contractAttachmentRecord
	if err == nil {
		record, err = readAttachmentProof(path, key, verified.ProofDigest == key)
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

// Proof objects use the existing catalog durable boundaries. A fault leaves an
// unreferenced temp/object, never a manifest that names unsynced proof bytes.
func (c *catalog) writeAttachmentProof(record contractAttachmentRecord) (contractAttachmentRecord, error) {
	record = summarizeAttachment(record)
	raw, err := json.Marshal(attachmentProofObject{Format: catalogFormat, Record: record})
	if err != nil {
		return contractAttachmentRecord{}, err
	}
	token, err := randomToken()
	if err != nil {
		return contractAttachmentRecord{}, fail(ioFailure, "attachment proof", versionRef{}, err)
	}
	dir := filepath.Join(c.root, "catalog")
	name := ".proof-" + token
	if err = c.writeObject(dir, name, raw, "manifest_write", "manifest_sync"); err != nil {
		return contractAttachmentRecord{}, err
	}
	key := digest(raw)
	record, err = readAttachmentProofFile(filepath.Join(dir, name), key)
	if err != nil {
		return contractAttachmentRecord{}, err
	}
	if err = os.Rename(filepath.Join(dir, name), filepath.Join(dir, key+".proof")); err != nil {
		return contractAttachmentRecord{}, fail(ioFailure, "attachment proof", versionRef{}, err)
	}
	if err = c.point("manifest_rename"); err != nil {
		return contractAttachmentRecord{}, err
	}
	if err = syncDirectory(dir); err != nil {
		return contractAttachmentRecord{}, fail(ioFailure, "attachment proof", versionRef{}, err)
	}
	if err = c.point("catalog_dir_sync"); err != nil {
		return contractAttachmentRecord{}, err
	}
	c.rememberAttachmentProof(record)
	return record, nil
}
