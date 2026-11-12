package persistence

import "maps"

// Values are immutable after insertion. Copying these small digest maps keeps
// concurrent refreshes independent without copying or decoding event payloads.
type authoredObjectCache struct {
	records   map[string]AuthoredRecord
	segments  map[string][]AuthoredRecord
	manifests map[string]authoredManifest
}

func (c authoredObjectCache) clone() authoredObjectCache {
	out := authoredObjectCache{maps.Clone(c.records), maps.Clone(c.segments), maps.Clone(c.manifests)}
	if out.records == nil {
		out.records = map[string]AuthoredRecord{}
	}
	if out.segments == nil {
		out.segments = map[string][]AuthoredRecord{}
	}
	if out.manifests == nil {
		out.manifests = map[string]authoredManifest{}
	}
	return out
}

// Retain only the selected payloads and the two cleanup manifests in memory.
func (c authoredObjectCache) retain(manifest authoredManifest, pointer authoredPointer) authoredObjectCache {
	out := authoredObjectCache{records: map[string]AuthoredRecord{}, segments: map[string][]AuthoredRecord{}, manifests: map[string]authoredManifest{}}
	for _, digest := range manifest.Records {
		out.records[digest] = c.records[digest]
	}
	for _, segment := range manifest.Segments {
		out.segments[segment.Digest] = c.segments[segment.Digest]
	}
	out.manifests[pointer.Active] = manifest
	if previous, ok := c.manifests[pointer.Previous]; ok {
		out.manifests[pointer.Previous] = previous
	}
	return out
}
