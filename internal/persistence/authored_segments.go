package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func authoredEvent(kind AuthoredKind) bool {
	return kind == AuthoredSavingsEvents || kind == AuthoredCLIEvents
}

// Event payloads belong to sealed objects, never to a mutable append target.
// Replacing a tail retains its old digest through CURRENT.Previous.
func (s *AuthoredStore) writeEventSegments(next map[authoredKey]AuthoredRecord, changed map[authoredKey]bool, cache *authoredObjectCache) ([]authoredSegment, [][]authoredKey, error) {
	segments, keys := slices.Clone(s.segments), slices.Clone(s.segmentKeys)

	dirty := make(map[int]bool)
	additions := make(map[authoredKey]AuthoredRecord)
	for key := range changed {
		if !authoredEvent(key.kind) {
			continue
		}
		if index, found := s.locations[key]; found {
			dirty[index] = true
		} else {
			additions[key] = next[key]
		}
	}
	for _, key := range authoredSortedKeys(additions) {
		tail := len(keys) - 1
		if tail < 0 || len(keys[tail]) == maxAuthoredSegmentRecords {
			keys = append(keys, nil)
			segments = append(segments, authoredSegment{})
			tail++
		}
		if !dirty[tail] {
			keys[tail] = slices.Clone(keys[tail])
		}
		keys[tail] = append(keys[tail], key)
		dirty[tail] = true
	}
	for index := range dirty {
		records := make([]AuthoredRecord, 0, len(keys[index]))
		for _, key := range keys[index] {
			record, changed := next[key]
			if !changed {
				record = s.records[key]
			}
			records = append(records, record)
		}
		data, err := json.Marshal(records)
		if err != nil {
			return nil, nil, err
		}
		digest := authoredDigest(data)
		if _, err := s.writeAtomic("segment-"+digest+".json", data); err != nil {
			return nil, nil, fmt.Errorf("write authored segment: %w", err)
		}
		segments[index] = authoredSegment{Digest: digest, Count: len(records)}
		cache.segments[digest] = records
	}
	return segments, keys, nil
}

// Only the two complete durable roots retain objects. Writers call cleanup
// after CURRENT's directory sync; open and the next Write finish crash leftovers.
func (s *AuthoredStore) cleanup() error {
	cache := s.cache.clone()
	roots := make(map[string]bool)
	for _, digest := range []string{s.current.Active, s.current.Previous} {
		if digest == "" {
			continue
		}
		manifest, found := cache.manifests[digest]
		if !found {
			data, err := s.readObject("manifest", digest)
			if err != nil {
				return err
			}
			if err := decodeAuthoredJSON(data, &manifest); err != nil {
				return fmt.Errorf("cleanup authored manifest: %w: %w", ErrAuthoredInvalid, err)
			}
			cache.manifests[digest] = manifest
		}
		if manifest.Schema != authoredSchema {
			return fmt.Errorf("cleanup authored manifest schema %d, supported %d: %w", manifest.Schema, authoredSchema, ErrAuthoredInvalid)
		}
		roots["manifest-"+digest+".json"] = true
		for _, record := range manifest.Records {
			if !authoredDigestValid(record) {
				return fmt.Errorf("cleanup authored record digest: %w", ErrAuthoredInvalid)
			}
			roots["record-"+record+".json"] = true
		}
		for _, segment := range manifest.Segments {
			if !authoredDigestValid(segment.Digest) {
				return fmt.Errorf("cleanup authored segment digest: %w", ErrAuthoredInvalid)
			}
			roots["segment-"+segment.Digest+".json"] = true
		}
	}
	directory, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	removed := false
	for {
		entries, readErr := directory.ReadDir(64)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			managed := false
			for _, kind := range []string{"record-", "manifest-", "segment-"} {
				if strings.HasPrefix(name, kind) && strings.HasSuffix(name, ".json") && authoredDigestValid(strings.TrimSuffix(strings.TrimPrefix(name, kind), ".json")) {
					managed = true
					break
				}
			}
			if !managed && !strings.HasPrefix(name, ".authored-") || roots[name] {
				continue
			}
			if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("cleanup authored object %s: %w", name, err)
			}
			removed = true
		}
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			break
		}
	}
	if removed {
		if err := s.syncDirectory(s.dir); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.cache = cache
	s.mu.Unlock()
	return nil
}
