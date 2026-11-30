package store_sqlite

// W3C5DecodeMeta reads the actual stored BLOB with the pinned native codec.
func W3C5DecodeMeta(blob []byte) (map[string]any, error) { return decodeMeta(blob) }
