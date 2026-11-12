package persistence

import (
	"errors"
	"fmt"
	"os"
)

// A refresh carries only changed records. Immutable segment key lists are reused
// by digest, so selecting a new CURRENT never walks unchanged event history.
type authoredRefresh struct {
	current     authoredPointer
	cache       authoredObjectCache
	objects     map[authoredKey]string
	segments    []authoredSegment
	segmentKeys [][]authoredKey
	removed     map[authoredKey]struct{}
	added       map[authoredKey]AuthoredRecord
	locations   map[authoredKey]int
}

func loadAuthoredRefresh(dir string, pointer authoredPointer, cache authoredObjectCache, segments []authoredSegment, keys [][]authoredKey, readFile func(string) ([]byte, error), visited func()) (*authoredRefresh, error) {
	for attempt := 0; ; attempt++ {
		loaded, err := readAuthoredRefresh(dir, pointer, cache, segments, keys, readFile, visited)
		if err == nil {
			return loaded, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if attempt == authoredReadAttempts-1 {
			return nil, fmt.Errorf("%w: %w", ErrAuthoredMissingObject, err)
		}
		pointer, err = readAuthoredPointer(dir)
		if err != nil {
			return nil, err
		}
	}
}

func readAuthoredRefresh(dir string, pointer authoredPointer, cache authoredObjectCache, segments []authoredSegment, keys [][]authoredKey, readFile func(string) ([]byte, error), visited func()) (*authoredRefresh, error) {
	s := &AuthoredStore{dir: dir, readFile: readFile}
	out := &authoredRefresh{
		current: pointer, cache: authoredObjectCache{}.clone(),
		objects: make(map[authoredKey]string),
		removed: make(map[authoredKey]struct{}), added: make(map[authoredKey]AuthoredRecord), locations: make(map[authoredKey]int),
	}
	if pointer.Revision == 0 && pointer.Active == "" && pointer.Schema == 0 {
		for _, record := range cache.records {
			out.removed[record.key()] = struct{}{}
		}
		for _, segmentKeys := range keys {
			for _, key := range segmentKeys {
				out.removed[key] = struct{}{}
			}
		}
		return out, nil
	}
	if pointer.Schema != authoredSchema {
		return nil, fmt.Errorf("authored pointer schema %d, supported %d: %w", pointer.Schema, authoredSchema, ErrAuthoredInvalid)
	}
	if pointer.Revision == 0 || (pointer.Previous != "" && !authoredDigestValid(pointer.Previous)) {
		return nil, fmt.Errorf("authored pointer revision or previous digest: %w", ErrAuthoredInvalid)
	}
	manifest, found := cache.manifests[pointer.Active]
	if !found {
		data, err := s.readObject("manifest", pointer.Active)
		if err != nil {
			return nil, err
		}
		if err := decodeAuthoredJSON(data, &manifest); err != nil {
			return nil, fmt.Errorf("decode authored manifest: %w: %w", ErrAuthoredInvalid, err)
		}
	}
	if manifest.Schema != authoredSchema {
		return nil, fmt.Errorf("authored manifest schema %d, supported %d: %w", manifest.Schema, authoredSchema, ErrAuthoredInvalid)
	}
	if manifest.Revision != pointer.Revision {
		return nil, fmt.Errorf("authored manifest revision: %w", ErrAuthoredInvalid)
	}
	out.segments = manifest.Segments
	out.cache.manifests[pointer.Active] = manifest
	if previous, ok := cache.manifests[pointer.Previous]; ok {
		out.cache.manifests[pointer.Previous] = previous
	}
	for _, digest := range manifest.Records {
		record, known := cache.records[digest]
		if !known {
			data, err := s.readObject("record", digest)
			if err != nil {
				return nil, err
			}
			if err := decodeAuthoredJSON(data, &record); err != nil {
				return nil, fmt.Errorf("decode authored record: %w: %w", ErrAuthoredInvalid, err)
			}
			record, err = normalizeAuthoredRecord(record)
			if err != nil {
				return nil, err
			}
		}
		if authoredEvent(record.Kind) {
			return nil, fmt.Errorf("event outside authored segment: %w", ErrAuthoredInvalid)
		}
		if _, duplicate := out.objects[record.key()]; duplicate {
			return nil, fmt.Errorf("duplicate authored record %s/%s: %w", record.Kind, record.ID, ErrAuthoredInvalid)
		}
		out.objects[record.key()] = digest
		out.cache.records[digest] = record
		if !known {
			if visited != nil {
				visited()
			}
			out.added[record.key()] = record
		}
	}
	for digest, record := range cache.records {
		if _, retained := out.cache.records[digest]; !retained {
			out.removed[record.key()] = struct{}{}
		}
	}
	positions := make(map[string]int, len(segments))
	for index, segment := range segments {
		positions[segment.Digest] = index
	}
	seen := make(map[string]struct{}, len(manifest.Segments))
	for index, segment := range manifest.Segments {
		if segment.Count <= 0 || segment.Count > maxAuthoredSegmentRecords {
			return nil, fmt.Errorf("authored segment count %d: %w", segment.Count, ErrAuthoredInvalid)
		}
		if _, duplicate := seen[segment.Digest]; duplicate {
			return nil, fmt.Errorf("duplicate authored event: %w", ErrAuthoredInvalid)
		}
		seen[segment.Digest] = struct{}{}
		if old, known := positions[segment.Digest]; known {
			if len(keys[old]) != segment.Count {
				return nil, fmt.Errorf("authored segment count mismatch: %w", ErrAuthoredInvalid)
			}
			out.segmentKeys = append(out.segmentKeys, keys[old])
			out.cache.segments[segment.Digest] = cache.segments[segment.Digest]
			if old != index {
				for _, key := range keys[old] {
					if visited != nil {
						visited()
					}
					out.locations[key] = index
				}
			}
			continue
		}
		data, err := s.readObject("segment", segment.Digest)
		if err != nil {
			return nil, err
		}
		var records []AuthoredRecord
		if err := decodeAuthoredJSON(data, &records); err != nil {
			return nil, fmt.Errorf("decode authored segment: %w: %w", ErrAuthoredInvalid, err)
		}
		if len(records) != segment.Count {
			return nil, fmt.Errorf("authored segment count mismatch: %w", ErrAuthoredInvalid)
		}
		var segmentKeys []authoredKey
		for i, record := range records {
			if visited != nil {
				visited()
			}
			record, err = normalizeAuthoredRecord(record)
			if err != nil {
				return nil, err
			}
			if !authoredEvent(record.Kind) {
				return nil, fmt.Errorf("non-event in authored segment: %w", ErrAuthoredInvalid)
			}
			key := record.key()
			if _, duplicate := out.added[key]; duplicate {
				return nil, fmt.Errorf("duplicate authored event: %w", ErrAuthoredInvalid)
			}
			records[i] = record
			out.added[key], out.locations[key] = record, index
			segmentKeys = append(segmentKeys, key)
		}
		out.cache.segments[segment.Digest] = records
		out.segmentKeys = append(out.segmentKeys, segmentKeys)
	}
	for index, segment := range segments {
		if _, retained := seen[segment.Digest]; !retained {
			for _, key := range keys[index] {
				if visited != nil {
					visited()
				}
				out.removed[key] = struct{}{}
			}
		}
	}
	return out, nil
}

// Validate collisions before changing any live index. A failed refresh leaves
// the last complete in-memory snapshot intact, never a surviving subset.
func (s *AuthoredStore) applyRefresh(loaded *authoredRefresh) error {
	for key := range loaded.added {
		_, removed := loaded.removed[key]
		if _, exists := s.records[key]; exists && !removed {
			if authoredEvent(key.kind) {
				return fmt.Errorf("duplicate authored event: %w", ErrAuthoredInvalid)
			}
			return fmt.Errorf("duplicate authored record %s/%s: %w", key.kind, key.id, ErrAuthoredInvalid)
		}
	}
	for key := range loaded.removed {
		delete(s.records, key)
		family := authoredFamily{key.kind, key.repo}
		delete(s.families[family], key)
		if len(s.families[family]) == 0 {
			delete(s.families, family)
			delete(s.eventMax, key.kind)
		}
		delete(s.locations, key)
	}
	for _, record := range loaded.added {
		s.indexRecord(record)
	}
	for key, index := range loaded.locations {
		s.locations[key] = index
	}
	s.current, s.objects = loaded.current, loaded.objects
	s.segments, s.segmentKeys = loaded.segments, loaded.segmentKeys
	s.cache = loaded.cache
	return nil
}
