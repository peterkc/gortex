package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

var (
	ErrAuthoredUnsupportedFilesystem = errors.New("authored store requires a supported local filesystem")
	ErrAuthoredUnsupportedPlatform   = errors.New("authored record store requires darwin or linux")
	ErrAuthoredMissingObject         = errors.New("authored selected object is missing after reload")
	ErrAuthoredCleanup               = errors.New("authored snapshot committed but cleanup is incomplete")
	ErrAuthoredMissingCurrent        = errors.New("authored record objects exist but CURRENT is missing")
	ErrAuthoredInvalid               = errors.New("invalid authored record store")
	ErrAuthoredConflict              = errors.New("authored revision conflict")
	ErrAuthoredBusy                  = errors.New("authored record writer is busy")
	ErrAuthoredClosed                = errors.New("authored record store is closed")
	ErrAuthoredIndeterminate         = errors.New("authored publication needs close and reopen to reconcile")
)

const authoredSchema = 1
const maxAuthoredFileBytes = 64 << 20
const maxAuthoredSegmentRecords = 1024
const authoredReadAttempts = 3

type authoredManifest struct {
	Schema   int               `json:"schema"`
	Revision uint64            `json:"revision"`
	Records  []string          `json:"records"`
	Segments []authoredSegment `json:"segments,omitempty"`
}

type authoredSegment struct {
	Digest string `json:"digest"`
	Count  int    `json:"count"`
}

type authoredPointer struct {
	Schema   int    `json:"schema"`
	Revision uint64 `json:"revision"`
	Active   string `json:"active"`
	Previous string `json:"previous,omitempty"`
}

// AuthoredStore owns one versioned authored snapshot, not a graph transaction.
// A path-cached handle serializes local writers; the OS lock covers one Write.
// Production still selects SidecarStore until validated migration.
type AuthoredStore struct {
	mu            sync.Mutex
	writeMu       sync.Mutex
	dir           string
	lock          *flock.Flock
	current       authoredPointer
	records       map[authoredKey]AuthoredRecord
	objects       map[authoredKey]string
	locations     map[authoredKey]int
	cache         authoredObjectCache
	readFile      func(string) ([]byte, error)
	segments      []authoredSegment
	segmentKeys   [][]authoredKey
	holders       int // protected by authoredCacheMu
	publishing    bool
	closed        bool
	indeterminate bool
	syncDirectory func(string) error
	syncFile      func(*os.File) error
}

var (
	authoredCacheMu sync.Mutex
	authoredCache   = map[string]*AuthoredStore{}
)

// OpenAuthoredStore opens a separate directory without importing or selecting
// any SQLite data. The parent directory must already exist. Only CURRENT names
// active data. Each successful open holds one reference to the absolute-path owner.
func OpenAuthoredStore(dir string) (*AuthoredStore, error) {
	return openAuthoredStore(dir, authoredSupportedFilesystem)
}

func openAuthoredStore(dir string, filesystem func(string) error) (_ *AuthoredStore, err error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil, fmt.Errorf("open authored store on %s: %w", runtime.GOOS, ErrAuthoredUnsupportedPlatform)
	}
	if dir == "" {
		return nil, fmt.Errorf("open authored store: empty directory: %w", ErrAuthoredInvalid)
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	authoredCacheMu.Lock()
	store := authoredCache[dir]
	if store != nil {
		store.holders++
	}
	authoredCacheMu.Unlock()
	if store != nil {
		if err := store.reconcile(); err != nil {
			_ = store.Close()
			return nil, err
		}
		return store, nil
	}
	if err := filesystem(dir); err != nil {
		return nil, fmt.Errorf("open authored filesystem: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("open authored directory: %w", err)
	}
	// Refuse storage that cannot support the directory-sync durability promise.
	if err := syncAuthoredDirectory(dir); err != nil {
		return nil, fmt.Errorf("open authored directory sync: %w", err)
	}
	if err := syncAuthoredDirectory(filepath.Dir(dir)); err != nil {
		return nil, fmt.Errorf("open authored parent sync: %w", err)
	}
	owner := &AuthoredStore{dir: dir, lock: flock.New(filepath.Join(dir, "LOCK")), syncDirectory: syncAuthoredDirectory, syncFile: (*os.File).Sync}
	if err := owner.lockWriter(); err != nil {
		return nil, err
	}
	held := true
	defer func() {
		if held {
			err = errors.Join(err, owner.lock.Unlock())
		}
	}()
	s, err := loadAuthoredSnapshot(dir)
	if err != nil {
		return nil, err
	}
	s.lock, s.syncDirectory, s.syncFile = owner.lock, owner.syncDirectory, owner.syncFile
	if err := s.cleanup(); err != nil {
		return nil, err
	}
	// The shared flock object must be unlocked before another local holder
	// can find it in the cache and start a Write.
	held = false
	if err := owner.lock.Unlock(); err != nil {
		return nil, err
	}
	authoredCacheMu.Lock()
	store = authoredCache[dir]
	if store == nil {
		s.holders = 1
		authoredCache[dir] = s
	} else {
		store.holders++
	}
	authoredCacheMu.Unlock()
	if store != nil {
		_ = owner.lock.Close()
		if err := store.reconcile(); err != nil {
			_ = store.Close()
			return nil, err
		}
		return store, nil
	}
	return s, nil
}

// Reopening reconciles an uncertain publication for every remaining holder.
func (s *AuthoredStore) reconcile() (err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	uncertain := s.indeterminate
	s.mu.Unlock()
	if !uncertain {
		return nil
	}
	if err := s.lockWriter(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.lock.Unlock()) }()
	loaded, err := loadAuthoredSnapshot(s.dir)
	if err != nil {
		return err
	}
	loaded.syncDirectory = s.syncDirectory
	if err := loaded.cleanup(); err != nil {
		return err
	}
	s.mu.Lock()
	s.current, s.records, s.objects = loaded.current, loaded.records, loaded.objects
	s.segments, s.segmentKeys = loaded.segments, loaded.segmentKeys
	s.cache, s.locations = loaded.cache, loaded.locations
	s.indeterminate = false
	s.mu.Unlock()
	return nil
}

func readAuthoredPointer(dir string) (authoredPointer, error) {
	pointer, err := readAuthoredFile(filepath.Join(dir, "CURRENT"))
	if errors.Is(err, os.ErrNotExist) {
		directory, openErr := os.Open(dir)
		if openErr != nil {
			return authoredPointer{}, openErr
		}
		defer directory.Close()
		for {
			entries, readErr := directory.ReadDir(64)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "manifest-") {
					// A crash before the first CURRENT and a deleted committed CURRENT
					// have the same bytes. Neither can be automatically deleted safely.
					return authoredPointer{}, fmt.Errorf("authored manifest exists without CURRENT; restore CURRENT from backup, or remove this store only if it never completed a write: %w", ErrAuthoredMissingCurrent)
				}
			}
			if readErr == io.EOF {
				return authoredPointer{}, nil
			}
			if readErr != nil {
				return authoredPointer{}, readErr
			}
		}
	}
	if err != nil {
		return authoredPointer{}, fmt.Errorf("read authored pointer: %w", err)
	}
	var current authoredPointer
	if err := decodeAuthoredJSON(pointer, &current); err != nil {
		return current, fmt.Errorf("decode authored pointer: %w: %w", ErrAuthoredInvalid, err)
	}
	if current.Schema != authoredSchema {
		return current, fmt.Errorf("authored pointer schema %d, supported %d: %w", current.Schema, authoredSchema, ErrAuthoredInvalid)
	}
	return current, nil
}

func loadAuthoredSnapshot(dir string) (*AuthoredStore, error) {
	pointer, err := readAuthoredPointer(dir)
	if err != nil {
		return nil, err
	}
	return loadAuthoredSnapshotFrom(dir, pointer)
}

// An unpinned reader may lose an old object to cleanup after selecting CURRENT.
// Reload the whole pointer, never return the surviving subset or an empty view.
func loadAuthoredSnapshotFrom(dir string, pointer authoredPointer) (*AuthoredStore, error) {
	return loadAuthoredSnapshotCached(dir, pointer, authoredObjectCache{}, readAuthoredFile)
}

func loadAuthoredSnapshotCached(dir string, pointer authoredPointer, cache authoredObjectCache, readFile func(string) ([]byte, error)) (*AuthoredStore, error) {
	for attempt := 0; ; attempt++ {
		s, err := readAuthoredSnapshotCached(dir, pointer, cache, readFile)
		if err == nil {
			return s, nil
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

func readAuthoredSnapshotAt(dir string, pointer authoredPointer) (*AuthoredStore, error) {
	return readAuthoredSnapshotCached(dir, pointer, authoredObjectCache{}, readAuthoredFile)
}

func readAuthoredSnapshotCached(dir string, pointer authoredPointer, cache authoredObjectCache, readFile func(string) ([]byte, error)) (*AuthoredStore, error) {
	s := &AuthoredStore{dir: dir, current: pointer, records: make(map[authoredKey]AuthoredRecord), objects: make(map[authoredKey]string), locations: make(map[authoredKey]int), cache: authoredObjectCache{}.clone(), readFile: readFile}
	if pointer.Revision == 0 && pointer.Active == "" && pointer.Schema == 0 {
		return s, nil
	}
	if s.current.Schema != authoredSchema {
		return nil, fmt.Errorf("authored pointer schema %d, supported %d: %w", s.current.Schema, authoredSchema, ErrAuthoredInvalid)
	}
	if s.current.Revision == 0 ||
		(s.current.Previous != "" && !authoredDigestValid(s.current.Previous)) {
		return nil, fmt.Errorf("authored pointer revision or previous digest: %w", ErrAuthoredInvalid)
	}
	manifest, found := cache.manifests[s.current.Active]
	if !found {
		manifestData, err := s.readObject("manifest", s.current.Active)
		if err != nil {
			return nil, err
		}
		if err := decodeAuthoredJSON(manifestData, &manifest); err != nil {
			return nil, fmt.Errorf("decode authored manifest: %w: %w", ErrAuthoredInvalid, err)
		}
	}
	if manifest.Schema != authoredSchema {
		return nil, fmt.Errorf("authored manifest schema %d, supported %d: %w", manifest.Schema, authoredSchema, ErrAuthoredInvalid)
	}
	if manifest.Revision != s.current.Revision {
		return nil, fmt.Errorf("authored manifest revision: %w", ErrAuthoredInvalid)
	}
	s.cache.manifests[s.current.Active] = manifest
	for _, digest := range manifest.Records {
		record, found := cache.records[digest]
		if !found {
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
		s.cache.records[digest] = record
		if authoredEvent(record.Kind) {
			return nil, fmt.Errorf("event outside authored segment: %w", ErrAuthoredInvalid)
		}
		if _, duplicate := s.records[record.key()]; duplicate {
			return nil, fmt.Errorf("duplicate authored record %s/%s: %w", record.Kind, record.ID, ErrAuthoredInvalid)
		}
		s.records[record.key()] = record
		s.objects[record.key()] = digest
	}
	s.segments = manifest.Segments
	for index, segment := range manifest.Segments {
		if segment.Count <= 0 || segment.Count > maxAuthoredSegmentRecords {
			return nil, fmt.Errorf("authored segment count %d: %w", segment.Count, ErrAuthoredInvalid)
		}
		records, found := cache.segments[segment.Digest]
		if !found {
			data, err := s.readObject("segment", segment.Digest)
			if err != nil {
				return nil, err
			}
			if err := decodeAuthoredJSON(data, &records); err != nil {
				return nil, fmt.Errorf("decode authored segment: %w: %w", ErrAuthoredInvalid, err)
			}
			for i, record := range records {
				record, err = normalizeAuthoredRecord(record)
				if err != nil {
					return nil, err
				}
				records[i] = record
			}
		}
		s.cache.segments[segment.Digest] = records
		if len(records) != segment.Count {
			return nil, fmt.Errorf("authored segment count mismatch: %w", ErrAuthoredInvalid)
		}
		var keys []authoredKey
		for _, record := range records {
			if !authoredEvent(record.Kind) {
				return nil, fmt.Errorf("non-event in authored segment: %w", ErrAuthoredInvalid)
			}
			if _, exists := s.records[record.key()]; exists {
				return nil, fmt.Errorf("duplicate authored event: %w", ErrAuthoredInvalid)
			}
			s.records[record.key()] = record
			keys = append(keys, record.key())
			s.locations[record.key()] = index
		}
		s.segmentKeys = append(s.segmentKeys, keys)
	}
	if previous, found := cache.manifests[pointer.Previous]; found {
		s.cache.manifests[pointer.Previous] = previous
	}
	return s, nil
}

func authoredDigest(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func authoredDigestValid(digest string) bool {
	decoded, err := hex.DecodeString(digest)
	return err == nil && len(decoded) == sha256.Size && strings.ToLower(digest) == digest
}

func (s *AuthoredStore) readObject(kind, digest string) ([]byte, error) {
	if !authoredDigestValid(digest) {
		return nil, fmt.Errorf("authored %s digest: %w", kind, ErrAuthoredInvalid)
	}
	readFile := s.readFile
	if readFile == nil {
		readFile = readAuthoredFile
	}
	data, err := readFile(filepath.Join(s.dir, kind+"-"+digest+".json"))
	if err != nil {
		return nil, fmt.Errorf("read authored %s %s: %w", kind, digest, err)
	}
	if authoredDigest(data) != digest {
		return nil, fmt.Errorf("authored %s %s hash mismatch: %w", kind, digest, ErrAuthoredInvalid)
	}
	return data, nil
}

func (s *AuthoredStore) ready() error {
	if s.closed {
		return ErrAuthoredClosed
	}
	if s.indeterminate {
		return ErrAuthoredIndeterminate
	}
	return nil
}

// Snapshot returns owned copies, including tombstones, in composite-key order.
func (s *AuthoredStore) Snapshot() (uint64, []AuthoredRecord, error) {
	s.mu.Lock()
	if err := s.ready(); err != nil {
		s.mu.Unlock()
		return 0, nil, err
	}
	before := s.current
	cache, readFile := s.cache, s.readFile
	if s.publishing {
		defer s.mu.Unlock()
		return before.Revision, authoredSortedRecords(s.records), nil
	}
	s.mu.Unlock()
	pointer, err := readAuthoredPointer(s.dir)
	if err != nil && (before.Revision != 0 || !errors.Is(err, ErrAuthoredMissingCurrent)) {
		return 0, nil, err
	}
	var loaded *AuthoredStore
	if pointer != before {
		loaded, err = loadAuthoredSnapshotCached(s.dir, pointer, cache, readFile)
		if err != nil {
			return 0, nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return 0, nil, err
	}
	if loaded != nil && !s.publishing && s.current == before {
		s.current, s.records, s.objects = loaded.current, loaded.records, loaded.objects
		s.segments, s.segmentKeys = loaded.segments, loaded.segmentKeys
		s.cache, s.locations = loaded.cache, loaded.locations
	}
	return s.current.Revision, authoredSortedRecords(s.records), nil
}

func authoredSortedRecords(records map[authoredKey]AuthoredRecord) []AuthoredRecord {
	out := make([]AuthoredRecord, 0, len(records))
	for _, key := range authoredSortedKeys(records) {
		record := records[key]
		record.Data = bytes.Clone(record.Data)
		out = append(out, record)
	}
	return out
}

func authoredSortedKeys[V any](records map[authoredKey]V) []authoredKey {
	keys := slices.Collect(maps.Keys(records))
	slices.SortFunc(keys, func(a, b authoredKey) int {
		if cmp := strings.Compare(string(a.kind), string(b.kind)); cmp != 0 {
			return cmp
		}
		if cmp := strings.Compare(a.repo, b.repo); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.id, b.id)
	})
	return keys
}

// Write publishes all updates together. Each record's Revision is its expected
// previous revision plus one (one for a new identity). Unrelated writes merge;
// a stale record guard refuses the whole batch. Identical stored revisions are
// idempotent no-ops. Snapshot's store revision is informational, not a guard.
// A post-rename sync failure is indeterminate and requires close and reopen.
func (s *AuthoredStore) Write(updates []AuthoredRecord) error {
	return s.write(updates, authoredWriteOptions{allowIdentical: true})
}

type authoredWriteOptions struct {
	allowIdentical bool
	build          func() ([]AuthoredRecord, error)
}

func (s *AuthoredStore) write(updates []AuthoredRecord, options authoredWriteOptions) (err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	if err := s.ready(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.publishing = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.publishing = false
		s.mu.Unlock()
	}()
	if err := s.lockWriter(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.lock.Unlock()) }()
	pointer, err := readAuthoredPointer(s.dir)
	if err != nil {
		return err
	}
	if pointer != s.current {
		loaded, err := loadAuthoredSnapshotCached(s.dir, pointer, s.cache, s.readFile)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.current, s.records, s.objects = loaded.current, loaded.records, loaded.objects
		s.segments, s.segmentKeys = loaded.segments, loaded.segmentKeys
		s.cache, s.locations = loaded.cache, loaded.locations
		s.mu.Unlock()
	}
	if err := s.cleanup(); err != nil {
		return err
	}
	if options.build != nil {
		updates, err = options.build()
		if err != nil {
			return err
		}
	}
	firstPublication, replaced := s.current.Revision == 0, false
	defer func() {
		if err != nil && firstPublication && !replaced {
			// The lock excludes other writers; startup cleanup removed record-only
			// leftovers before this attempt. Only this Write's objects can remain.
			err = errors.Join(err, s.cleanup())
		}
	}()
	next := make(map[authoredKey]AuthoredRecord, len(updates))
	changed := make(map[authoredKey]bool, len(updates))
	for _, update := range updates {
		record, err := normalizeAuthoredRecord(update)
		if err != nil {
			return err
		}
		key := record.key()
		previous, exists := next[key]
		if !exists {
			previous = s.records[key]
		}
		if options.allowIdentical && record.Revision == previous.Revision && record.Tombstone == previous.Tombstone && bytes.Equal(record.Data, previous.Data) {
			continue
		}
		if changed[key] || record.Revision != previous.Revision+1 {
			return fmt.Errorf("authored %s/%s revision %d: %w", record.Kind, record.ID, record.Revision, ErrAuthoredConflict)
		}
		changed[key] = true
		next[key] = record
	}
	if len(changed) == 0 {
		return nil
	}
	if s.current.Revision == ^uint64(0) {
		return fmt.Errorf("authored snapshot revision exhausted: %w", ErrAuthoredConflict)
	}
	objects := maps.Clone(s.objects)
	cache := s.cache.clone()
	manifest := authoredManifest{Schema: authoredSchema, Revision: s.current.Revision + 1}
	for key, record := range next {
		if authoredEvent(key.kind) {
			continue
		}
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		digest := authoredDigest(data)
		if _, err := s.writeAtomic("record-"+digest+".json", data); err != nil {
			return fmt.Errorf("write authored record: %w", err)
		}
		objects[key] = digest
		cache.records[digest] = record
	}
	// Only snapshot records contribute per-record references to the manifest.
	for _, key := range authoredSortedKeys(objects) {
		manifest.Records = append(manifest.Records, objects[key])
	}
	segments, segmentKeys, err := s.writeEventSegments(next, changed, &cache)
	if err != nil {
		return err
	}
	manifest.Segments = segments
	manifestData, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	digest := authoredDigest(manifestData)
	if _, err := s.writeAtomic("manifest-"+digest+".json", manifestData); err != nil {
		return fmt.Errorf("write authored manifest: %w", err)
	}
	if err := s.syncDirectory(s.dir); err != nil {
		return fmt.Errorf("sync authored objects: %w", err)
	}
	pointer = authoredPointer{Schema: authoredSchema, Revision: manifest.Revision, Active: digest, Previous: s.current.Active}
	pointerData, err := json.Marshal(pointer)
	if err != nil {
		return err
	}
	replaced, err = s.writeAtomic("CURRENT", pointerData)
	if err != nil {
		if replaced {
			s.mu.Lock()
			s.indeterminate = true
			s.mu.Unlock()
			return fmt.Errorf("sync authored pointer: %w: %w", ErrAuthoredIndeterminate, err)
		}
		return fmt.Errorf("write authored pointer: %w", err)
	}
	// Directory sync is acknowledged before exposing the new snapshot in memory.
	s.mu.Lock()
	for key, record := range next {
		s.records[key] = record
	}
	for index, segment := range segments {
		if index >= len(s.segments) || segment.Digest != s.segments[index].Digest {
			for _, key := range segmentKeys[index] {
				s.locations[key] = index
			}
		}
	}
	s.current, s.objects = pointer, objects
	s.segments, s.segmentKeys = segments, segmentKeys
	s.cache = cache.retain(manifest, pointer)
	s.mu.Unlock()
	if err := s.cleanup(); err != nil {
		return fmt.Errorf("%w: %w", ErrAuthoredCleanup, err)
	}
	return nil
}

// writeAtomic validates the exact bytes read back from the synced temporary
// file. The input was marshaled only after schema validation. The caller syncs
// the immutable-object directory once before writing CURRENT. A failed CURRENT
// directory sync returns replaced=true so the caller can refuse further use.
func (s *AuthoredStore) writeAtomic(name string, data []byte) (replaced bool, err error) {
	if len(data) > maxAuthoredFileBytes {
		return false, fmt.Errorf("authored file exceeds %d bytes: %w", maxAuthoredFileBytes, ErrAuthoredInvalid)
	}
	file, err := os.CreateTemp(s.dir, ".authored-*")
	if err != nil {
		return false, err
	}
	defer func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}()
	if _, err := file.Write(data); err != nil {
		return false, err
	}
	if err := s.syncFile(file); err != nil {
		return false, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return false, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != authoredDigest(data) {
		return false, fmt.Errorf("authored temporary file hash mismatch: %w", ErrAuthoredInvalid)
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(file.Name(), filepath.Join(s.dir, name)); err != nil {
		return false, err
	}
	if name == "CURRENT" {
		return true, s.syncDirectory(s.dir)
	}
	return true, nil
}

func syncAuthoredDirectory(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

// Close releases one successful OpenAuthoredStore call. Each successful Open
// must have exactly one Close: a repeated Close can release another holder.
// The last release waits for the writer and closes the cached owner; records
// stay on disk.
func (s *AuthoredStore) Close() error {
	authoredCacheMu.Lock()
	if authoredCache[s.dir] != s {
		authoredCacheMu.Unlock()
		return nil
	}
	s.holders--
	if s.holders != 0 {
		authoredCacheMu.Unlock()
		return nil
	}
	delete(authoredCache, s.dir)
	authoredCacheMu.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.lock.Close()
}

func readAuthoredFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAuthoredFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAuthoredFileBytes {
		return nil, fmt.Errorf("authored file exceeds %d bytes: %w", maxAuthoredFileBytes, ErrAuthoredInvalid)
	}
	return data, nil
}

func (s *AuthoredStore) lockWriter() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("lock authored writer: %w: %w", ErrAuthoredBusy, err)
		}
		return fmt.Errorf("lock authored writer: %w", err)
	}
	return nil
}
