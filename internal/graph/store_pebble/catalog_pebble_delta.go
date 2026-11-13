package store_pebble

import (
	"encoding/json"
	"sort"
	"strconv"
)

// Only a candidate owns this set. The admitted current model never retains it.
// It records changed keys, not a second current model or retained baseline.
type catalogChangeSet struct {
	keys           map[string]bool
	proofs         map[string][]byte
	verifiedProofs map[string]contractAttachmentRecord
}

func (m *catalogManifest) changed(key string) {
	if m.pending != nil {
		m.pending.keys[key] = true
	}
}
func (m *catalogManifest) changedGeneration(id int64) {
	m.changed("generation/" + strconv.FormatInt(id, 10))
}
func catalogDeleteRecord(m *catalogManifest, key string) {
	if _, exists := m.Records[key]; exists {
		delete(m.Records, key)
		m.changed("record/" + key)
	}
}
func catalogCandidateRows(m catalogManifest) ([]catalogPebbleChange, error) {
	keys := make([]string, 0, len(m.pending.keys))
	for key := range m.pending.keys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	changes := make([]catalogPebbleChange, 0, len(keys))
	for _, key := range keys {
		raw, found, err := catalogPebbleManifestRow(m, key)
		if err != nil {
			return nil, err
		}
		changes = append(changes, catalogPebbleChange{Key: key, Value: raw, Delete: !found})
	}
	return changes, nil
}
func catalogCandidateFingerprint(m catalogManifest) (string, error) {
	changes, err := catalogCandidateRows(m)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return "", err
	}
	return digest(raw), nil
}
