//go:build darwin || linux

package store_pebble

import "encoding/json"

func marshalCatalogManifest(manifest catalogManifest) ([]byte, error) {
	manifest.Attachments = attachmentReferences(manifest.Attachments)
	return json.Marshal(manifest)
}

func marshalCatalogHistory(m catalogManifest) ([]byte, map[string][]byte, error) {
	raw, pages, _, err := marshalCatalogHistoryCached(m, nil)
	return raw, pages, err
}
func packCatalogHistory(entries []catalogHistoryEntry) (string, map[string][]byte, error) {
	return packCatalogHistoryCached(entries, nil, newHistoryEncoding())
}
