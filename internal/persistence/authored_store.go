package persistence

import (
	"bytes"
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

	"github.com/gofrs/flock"
)

var (
	ErrAuthoredUnsupportedPlatform = errors.New("authored record store requires darwin or linux")
	ErrAuthoredMissingCurrent      = errors.New("authored record objects exist but CURRENT is missing")
	ErrAuthoredInvalid             = errors.New("invalid authored record store")
	ErrAuthoredConflict            = errors.New("authored revision conflict")
	ErrAuthoredBusy                = errors.New("authored record store is already open")
	ErrAuthoredClosed              = errors.New("authored record store is closed")
	ErrAuthoredIndeterminate       = errors.New("authored publication needs close and reopen to reconcile")
)

const authoredSchema = 1
const maxAuthoredFileBytes = 64 << 20

type authoredManifest struct {
	Schema   int      `json:"schema"`
	Revision uint64   `json:"revision"`
	Records  []string `json:"records"`
}

type authoredPointer struct {
	Schema   int    `json:"schema"`
	Revision uint64 `json:"revision"`
	Active   string `json:"active"`
	Previous string `json:"previous,omitempty"`
}

// AuthoredStore owns one versioned authored snapshot, not a graph transaction.
// Open holds an exclusive OS lock until Close. A mutex serializes publication
// and reads. Production still selects SidecarStore until validated migration.
type AuthoredStore struct {
	mu            sync.Mutex
	writeMu       sync.Mutex
	dir           string
	lock          *flock.Flock
	current       authoredPointer
	records       map[authoredKey]AuthoredRecord
	objects       map[authoredKey]string
	closed        bool
	indeterminate bool
	syncDirectory func(string) error
	syncFile      func(*os.File) error
}

// OpenAuthoredStore opens a separate directory without importing or selecting
// any SQLite data. The parent directory must already exist. Only CURRENT
// names active data. With CURRENT present, abandoned temporary files and
// unreferenced immutable objects are ignored, never selected.
func OpenAuthoredStore(dir string) (_ *AuthoredStore, err error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil, fmt.Errorf("open authored store on %s: %w", runtime.GOOS, ErrAuthoredUnsupportedPlatform)
	}
	if dir == "" {
		return nil, fmt.Errorf("open authored store: empty directory: %w", ErrAuthoredInvalid)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("open authored directory: %w", err)
	}
	lock := flock.New(filepath.Join(dir, "LOCK"))
	locked, err := lock.TryLock()
	if err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("open authored owner: %w", err)
	}
	if !locked {
		_ = lock.Close()
		return nil, fmt.Errorf("open authored owner: %w", ErrAuthoredBusy)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, lock.Close())
		}
	}()
	// Refuse storage that cannot support the directory-sync durability promise.
	if err := syncAuthoredDirectory(dir); err != nil {
		return nil, fmt.Errorf("open authored directory sync: %w", err)
	}
	if err := syncAuthoredDirectory(filepath.Dir(dir)); err != nil {
		return nil, fmt.Errorf("open authored parent sync: %w", err)
	}
	s := &AuthoredStore{dir: dir, lock: lock, records: make(map[authoredKey]AuthoredRecord), objects: make(map[authoredKey]string), syncDirectory: syncAuthoredDirectory, syncFile: (*os.File).Sync}
	pointer, err := readAuthoredFile(filepath.Join(dir, "CURRENT"))
	if errors.Is(err, os.ErrNotExist) {
		directory, openErr := os.Open(dir)
		if openErr != nil {
			return nil, openErr
		}
		defer directory.Close()
		for {
			entries, readErr := directory.ReadDir(64)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "manifest-") || strings.HasPrefix(entry.Name(), "record-") {
					return nil, fmt.Errorf("open authored store: %w", ErrAuthoredMissingCurrent)
				}
			}
			if readErr == io.EOF {
				return s, nil
			}
			if readErr != nil {
				return nil, readErr
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read authored pointer: %w", err)
	}
	if err := decodeAuthoredJSON(pointer, &s.current); err != nil {
		return nil, fmt.Errorf("decode authored pointer: %w: %w", ErrAuthoredInvalid, err)
	}
	if s.current.Schema != authoredSchema {
		return nil, fmt.Errorf("authored pointer schema %d, supported %d: %w", s.current.Schema, authoredSchema, ErrAuthoredInvalid)
	}
	if s.current.Revision == 0 ||
		(s.current.Previous != "" && !authoredDigestValid(s.current.Previous)) {
		return nil, fmt.Errorf("authored pointer revision or previous digest: %w", ErrAuthoredInvalid)
	}
	manifestData, err := s.readObject("manifest", s.current.Active)
	if err != nil {
		return nil, err
	}
	var manifest authoredManifest
	if err := decodeAuthoredJSON(manifestData, &manifest); err != nil {
		return nil, fmt.Errorf("decode authored manifest: %w: %w", ErrAuthoredInvalid, err)
	}
	if manifest.Schema != authoredSchema {
		return nil, fmt.Errorf("authored manifest schema %d, supported %d: %w", manifest.Schema, authoredSchema, ErrAuthoredInvalid)
	}
	if manifest.Revision != s.current.Revision {
		return nil, fmt.Errorf("authored manifest revision: %w", ErrAuthoredInvalid)
	}
	for _, digest := range manifest.Records {
		data, err := s.readObject("record", digest)
		if err != nil {
			return nil, err
		}
		var record AuthoredRecord
		if err := decodeAuthoredJSON(data, &record); err != nil {
			return nil, fmt.Errorf("decode authored record: %w: %w", ErrAuthoredInvalid, err)
		}
		record, err = normalizeAuthoredRecord(record)
		if err != nil {
			return nil, err
		}
		if _, duplicate := s.records[record.key()]; duplicate {
			return nil, fmt.Errorf("duplicate authored record %s/%s: %w", record.Kind, record.ID, ErrAuthoredInvalid)
		}
		s.records[record.key()] = record
		s.objects[record.key()] = digest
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
	data, err := readAuthoredFile(filepath.Join(s.dir, kind+"-"+digest+".json"))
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
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return 0, nil, err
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

func authoredSortedKeys(records map[authoredKey]AuthoredRecord) []authoredKey {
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

// Write publishes a complete snapshot after all updates pass validation. The
// snapshot must still have expectedRevision; each changed record must carry
// its previous revision plus one (or one for a new identity). An identical
// record at its stored revision is an idempotent no-op. Deletion is an
// explicit data-free tombstone. Validation failures leave CURRENT unchanged.
// A post-rename sync failure is indeterminate and requires close and reopen.
func (s *AuthoredStore) Write(expectedRevision uint64, updates []AuthoredRecord) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.ready(); err != nil {
		return err
	}
	if expectedRevision != s.current.Revision {
		return fmt.Errorf("authored snapshot expected %d, have %d: %w", expectedRevision, s.current.Revision, ErrAuthoredConflict)
	}
	next := make(map[authoredKey]AuthoredRecord, len(s.records)+len(updates))
	for key, record := range s.records {
		next[key] = record
	}
	changed := make(map[authoredKey]bool, len(updates))
	for _, update := range updates {
		record, err := normalizeAuthoredRecord(update)
		if err != nil {
			return err
		}
		key := record.key()
		previous := next[key]
		if record.Revision == previous.Revision && record.Tombstone == previous.Tombstone && bytes.Equal(record.Data, previous.Data) {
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
	manifest := authoredManifest{Schema: authoredSchema, Revision: s.current.Revision + 1}
	for _, key := range authoredSortedKeys(next) {
		if changed[key] {
			data, err := json.Marshal(next[key])
			if err != nil {
				return err
			}
			digest := authoredDigest(data)
			if _, err := s.writeAtomic("record-"+digest+".json", data); err != nil {
				return fmt.Errorf("write authored record: %w", err)
			}
			objects[key] = digest
		}
		manifest.Records = append(manifest.Records, objects[key])
	}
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
	pointer := authoredPointer{Schema: authoredSchema, Revision: manifest.Revision, Active: digest, Previous: s.current.Active}
	pointerData, err := json.Marshal(pointer)
	if err != nil {
		return err
	}
	replaced, err := s.writeAtomic("CURRENT", pointerData)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if replaced {
			s.indeterminate = true
			return fmt.Errorf("sync authored pointer: %w: %w", ErrAuthoredIndeterminate, err)
		}
		return fmt.Errorf("write authored pointer: %w", err)
	}
	// Directory sync is acknowledged before exposing the new snapshot in memory.
	s.current, s.records, s.objects = pointer, next, objects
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

// Close releases only the authored owner. Immutable snapshots and tombstones
// remain on disk; graph cleanup, rebuild and rollback have no authority here.
func (s *AuthoredStore) Close() error {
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
