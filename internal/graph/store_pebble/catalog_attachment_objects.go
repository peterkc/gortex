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

func (c *catalog) readCatalogManifest(path string, manifest *catalogManifest) ([]byte, error) {
	raw, err := readJSON(path, manifest)
	if err != nil {
		return nil, err
	}
	for key, reference := range manifest.Attachments {
		record, err := c.readAttachmentProof(reference.ProofDigest)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(reference, attachmentReference(record)) {
			return nil, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("attachment proof header mismatch"))
		}
		manifest.Attachments[key] = record
	}
	return raw, nil
}

func (c *catalog) readAttachmentProof(key string) (contractAttachmentRecord, error) {
	c.validationMu.Lock()
	defer c.validationMu.Unlock()
	if !validDigest(key) {
		return contractAttachmentRecord{}, fail(corruptPayload, "attachment proof", versionRef{}, errors.New("invalid attachment proof locator"))
	}
	if record, ok := c.attachmentProofs[key]; ok {
		return record, nil
	}
	record, err := readAttachmentProofFile(filepath.Join(c.root, "catalog", key+".proof"), key)
	if err != nil {
		return contractAttachmentRecord{}, err
	}
	if c.attachmentProofs == nil {
		c.attachmentProofs = make(map[string]contractAttachmentRecord)
	}
	c.attachmentProofs[key] = record
	return record, nil
}

func readAttachmentProofFile(path, key string) (contractAttachmentRecord, error) {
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
	return object.Record, nil
}

// Proof objects use the existing catalog durable boundaries. A fault leaves an
// unreferenced temp/object, never a manifest that names unsynced proof bytes.
func (c *catalog) writeAttachmentProof(record contractAttachmentRecord) (contractAttachmentRecord, error) {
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
	c.validationMu.Lock()
	if c.attachmentProofs == nil {
		c.attachmentProofs = make(map[string]contractAttachmentRecord)
	}
	c.attachmentProofs[key] = record
	c.validationMu.Unlock()
	return record, nil
}
