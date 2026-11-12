package store_pebble

func (c *catalog) IsNilMaterializerCatalog() bool { return c == nil }

func (s *store) BackendCatalog() any {
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return nil
	}
	return s.catalog
}
