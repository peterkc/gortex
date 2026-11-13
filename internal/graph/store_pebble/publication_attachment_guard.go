package store_pebble

import (
	"encoding/json"
	"maps"
	"reflect"
)

// onlyAddedAttachments requires publication exclusion. Normalize only fields
// explicitly permitted by X1-base; whole-struct equality rejects a change to
// every other field, including any field added to catalogManifest later.
func (c *catalog) onlyAddedAttachments(before, current catalogManifest) bool {
	before.pending, current.pending = nil, nil
	if current.Epoch <= before.Epoch {
		return false
	}
	added := maps.Clone(current.Attachments)
	for key, old := range before.Attachments {
		row, found := added[key]
		if !found || !reflect.DeepEqual(row, old) {
			return false
		}
		delete(added, key)
	}
	if len(added) == 0 {
		return false
	}
	attached := map[int64]bool{}
	epochs := map[uint64]bool{}
	highWater := before.GenerationHighWater
	for _, row := range added {
		if !c.attachmentProofVerified(row) || row.Epoch <= before.Epoch || row.Epoch > current.Epoch {
			return false
		}
		epochs[row.Epoch] = true
		attached[row.Attachment.PayloadGeneration] = true
		highWater = max(highWater, row.Attachment.PayloadGeneration)
	}
	if uint64(len(epochs)) != current.Epoch-before.Epoch {
		return false
	}
	if current.GenerationHighWater < highWater || current.GenerationHighWater > c.generationHighWater {
		return false
	}
	for id, old := range before.SealedGenerations {
		if current.SealedGenerations[id] != old {
			return false
		}
	}
	for id, reference := range current.SealedGenerations {
		if _, exists := before.SealedGenerations[id]; exists {
			continue
		}
		if !attached[id] {
			return false
		}
		entry := c.generations[id]
		if entry == nil {
			return false
		}
		native := entry.reference
		if entry.attempt != nil && entry.attempt.result != nil {
			native = entry.attempt.result.reference
		}
		if native != reference {
			return false
		}
	}
	// Index additions must be exactly those derived from the retained attachment
	// records. Old entries cannot disappear or change meaning.
	if validateContractAttachments(current) != nil {
		return false
	}
	for key, value := range before.PublishedInputs {
		if current.PublishedInputs[key] != value {
			return false
		}
	}
	for key, value := range before.PublishedSources {
		if current.PublishedSources[key] != value {
			return false
		}
	}
	operations := maps.Clone(current.Operations)
	for key, old := range before.Operations {
		row, found := operations[key]
		if !found {
			if !old.AdapterPublication {
				return false
			}
		} else if !reflect.DeepEqual(row, old) {
			return false
		}
		delete(operations, key)
	}
	if len(operations) != 1 {
		return false
	}
	versions := make(map[string]versionRef, len(before.Versions))
	for key, reference := range before.Versions {
		versions[key] = reference.Version
	}
	raw, err := json.Marshal(attachmentReferences(current.Attachments))
	if err != nil {
		return false
	}
	for key, row := range operations {
		if !row.AdapterPublication || row.CatalogTransition || row.InputDigest != digest(raw) || key != "contract-attachments-"+row.InputDigest || row.Operation != key || !validDigest(row.InputDigest) || row.InputDigest != row.PublicationDigest || row.Epoch != current.Epoch || !maps.Equal(row.Versions, versions) {
			return false
		}
	}
	normalized := current
	normalized.Epoch, normalized.Predecessor = before.Epoch, before.Predecessor
	normalized.GenerationHighWater, normalized.SealedGenerations = before.GenerationHighWater, before.SealedGenerations
	normalized.Attachments, normalized.PublishedInputs, normalized.PublishedSources = before.Attachments, before.PublishedInputs, before.PublishedSources
	normalized.Operations = before.Operations
	return reflect.DeepEqual(before, normalized)
}
