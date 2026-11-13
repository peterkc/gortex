package persistence

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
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
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
)

var (
	ErrAuthoredUnsupportedFilesystem = errors.New("authored store requires a supported local filesystem")
	ErrAuthoredUnsupportedPlatform   = errors.New("authored record store requires darwin or linux")
	ErrAuthoredMissingCurrent        = errors.New("authored candidate exists without selection.json; resume only its initialization or explicit migration")
	ErrAuthoredInvalid               = errors.New("invalid authored record store")
	ErrAuthoredConflict              = errors.New("authored revision conflict")
	ErrAuthoredClosed                = errors.New("authored record store is closed")
	ErrAuthoredIndeterminate         = errors.New("authored publication needs close and reopen to reconcile")
	ErrAuthoredReadOnly              = errors.New("authored record store is read-only")
)

const authoredSchema = 1
const maxAuthoredFileBytes = 64 << 20

// AuthoredStore is a record view of one separately owned Pebble DB. The scope
// retains the former sidecar partition; it is not another writable database.
// Adapters keep the original Kind/RepoKey/ID and their schema-1 wire records.
type AuthoredStore struct {
	engine        *authoredEngine
	dir           string
	scope         string
	root          bool
	holders       int // protected by authoredCacheMu; explicit low-level opens only
	recordVisited func()
}

type authoredEngine struct {
	mu            sync.RWMutex // joins reads and writes before closing the DB and native lock
	writeMu       sync.Mutex
	viewMu        sync.RWMutex
	published     *pebble.Snapshot
	db            *pebble.DB
	lock          *pebble.Lock
	closed        bool
	readOnly      bool
	indeterminate atomic.Bool
	fault         func(string) error
}

var (
	authoredCacheMu sync.Mutex
	authoredCache   = map[string]*AuthoredStore{}
)

// OpenAuthoredStore is the explicit low-level owner used by record adapters and
// fixtures. Runtime owners use the canonical DataDir layout, never old SQL paths.
func OpenAuthoredStore(dir string) (*AuthoredStore, error) {
	return openAuthoredStore(dir, authoredSupportedFilesystem)
}

func openAuthoredStore(dir string, filesystem func(string) error) (*AuthoredStore, error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil, fmt.Errorf("open authored store on %s: %w", runtime.GOOS, ErrAuthoredUnsupportedPlatform)
	}
	if dir == "" {
		return nil, fmt.Errorf("open authored store: empty directory: %w", ErrAuthoredInvalid)
	}
	dir, err := canonicalAuthoredPath(dir)
	if err != nil {
		return nil, err
	}
	authoredCacheMu.Lock()
	defer authoredCacheMu.Unlock()
	if s := authoredCache[dir]; s != nil {
		if s.engine.indeterminate.Load() {
			return nil, ErrAuthoredIndeterminate
		}
		s.holders++
		return s, nil
	}
	if err := filesystem(dir); err != nil {
		return nil, fmt.Errorf("open authored filesystem: %w", err)
	}
	paths := AuthoredPaths{DataDir: filepath.Dir(dir), Root: dir, DB: filepath.Join(dir, "db"), Selection: filepath.Join(dir, "selection.json")}
	s, err := openSelectedAuthored(paths, false)
	if err != nil {
		return nil, err
	}
	s.holders = 1
	authoredCache[dir] = s
	return s, nil
}

func (s *AuthoredStore) scoped(scope string) *AuthoredStore {
	return &AuthoredStore{engine: s.engine, dir: s.dir, scope: scope}
}

func (s *AuthoredStore) ready() error {
	if s.engine.closed {
		return ErrAuthoredClosed
	}
	if s.engine.indeterminate.Load() {
		return ErrAuthoredIndeterminate
	}
	return nil
}

// Snapshot returns caller-owned records, including tombstones, in the original
// composite-key order. Pebble pins one committed view, including its revision.
func (s *AuthoredStore) Snapshot() (uint64, []AuthoredRecord, error) {
	return s.snapshotAuthored(nil)
}

func (s *AuthoredStore) snapshotAuthored(reads []authoredRead) (uint64, []AuthoredRecord, error) {
	s.engine.mu.RLock()
	defer s.engine.mu.RUnlock()
	if err := s.ready(); err != nil {
		return 0, nil, err
	}
	s.engine.viewMu.RLock()
	defer s.engine.viewMu.RUnlock()
	snapshot := s.engine.published
	revision, err := authoredCounter(snapshot, s.metaKey("revision"))
	if err != nil {
		return 0, nil, err
	}
	records, err := s.selectedRecords(snapshot, reads)
	return revision, records, err
}

type authoredReader interface {
	Get([]byte) ([]byte, io.Closer, error)
	NewIter(*pebble.IterOptions) (*pebble.Iterator, error)
}

func authoredCounter(reader authoredReader, key []byte) (uint64, error) {
	raw, closer, err := reader.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(raw) != 8 {
		return 0, fmt.Errorf("authored counter %x: %w", key, ErrAuthoredInvalid)
	}
	return binary.BigEndian.Uint64(raw), nil
}

func authoredTuple(prefix byte, parts ...string) []byte {
	key := []byte{prefix}
	for _, part := range parts {
		key = binary.AppendUvarint(key, uint64(len(part)))
		key = append(key, part...)
	}
	return key
}
func (s *AuthoredStore) metaKey(name string) []byte { return authoredTuple('m', s.scope, name) }
func (s *AuthoredStore) recordKey(record AuthoredRecord) []byte {
	return authoredTuple('r', s.scope, string(record.Kind), record.RepoKey, record.ID)
}
func authoredPrefixEnd(prefix []byte) []byte {
	end := bytes.Clone(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 255 {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}

// Write checks all guards before applying one synced native batch. Identical
// revisions remain no-ops. No effect is retried after an uncertain commit.
func (s *AuthoredStore) Write(updates []AuthoredRecord) error {
	return s.write(updates, authoredWriteOptions{allowIdentical: true})
}

type authoredWriteOptions struct {
	allowIdentical bool
	build          func() ([]AuthoredRecord, error)
}

func (s *AuthoredStore) write(updates []AuthoredRecord, options authoredWriteOptions) error {
	s.engine.writeMu.Lock()
	defer s.engine.writeMu.Unlock()
	s.engine.mu.RLock()
	defer s.engine.mu.RUnlock()
	if err := s.ready(); err != nil {
		return err
	}
	if s.engine.readOnly {
		return ErrAuthoredReadOnly
	}
	var err error
	if options.build != nil {
		updates, err = options.build()
		if err != nil {
			return err
		}
	}
	next := make(map[authoredKey]AuthoredRecord, len(updates))
	for _, update := range updates {
		record, err := normalizeAuthoredRecord(update)
		if err != nil {
			return err
		}
		key := record.key()
		previous, changed := next[key]
		if !changed {
			previous, err = s.readRecord(s.engine.db, s.recordKey(record))
			if err != nil {
				return err
			}
		}
		if options.allowIdentical && record.Revision == previous.Revision && record.Tombstone == previous.Tombstone && bytes.Equal(record.Data, previous.Data) {
			continue
		}
		if changed || record.Revision != previous.Revision+1 {
			return fmt.Errorf("authored %s/%s revision %d: %w", record.Kind, record.ID, record.Revision, ErrAuthoredConflict)
		}
		next[key] = record
	}
	if len(next) == 0 {
		return nil
	}
	revision, err := authoredCounter(s.engine.db, s.metaKey("revision"))
	if err != nil {
		return err
	}
	if revision == ^uint64(0) {
		return fmt.Errorf("authored snapshot revision exhausted: %w", ErrAuthoredConflict)
	}
	batch := s.engine.db.NewBatch()
	defer batch.Close()
	maxima := map[AuthoredKind]uint64{}
	for _, record := range next {
		raw, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if len(raw) > maxAuthoredFileBytes {
			return fmt.Errorf("authored record exceeds %d bytes: %w", maxAuthoredFileBytes, ErrAuthoredInvalid)
		}
		if err = batch.Set(s.recordKey(record), raw, nil); err != nil {
			return err
		}
		if authoredEvent(record.Kind) {
			id, err := authoredEventID(record.ID)
			if err != nil {
				return err
			}
			maxima[record.Kind] = max(maxima[record.Kind], uint64(id))
		}
	}
	for kind, value := range maxima {
		key := s.metaKey("max/" + string(kind))
		previous, err := authoredCounter(s.engine.db, key)
		if err != nil {
			return err
		}
		if err = batch.Set(key, binary.BigEndian.AppendUint64(nil, max(previous, value)), nil); err != nil {
			return err
		}
	}
	if err = batch.Set(s.metaKey("revision"), binary.BigEndian.AppendUint64(nil, revision+1), nil); err != nil {
		return err
	}
	return s.engine.commit(batch)
}

func (e *authoredEngine) point(name string) error {
	if e.fault != nil {
		return e.fault(name)
	}
	return nil
}
func (e *authoredEngine) commit(batch *pebble.Batch) error {
	if err := e.point("before_commit"); err != nil {
		return err
	}
	if err := CommitMetadata(batch); err != nil {
		e.indeterminate.Store(true)
		return fmt.Errorf("%w: %w", ErrAuthoredIndeterminate, err)
	}
	if err := e.point("after_commit"); err != nil {
		e.indeterminate.Store(true)
		return fmt.Errorf("%w: %w", ErrAuthoredIndeterminate, err)
	}
	e.viewMu.Lock()
	previous := e.published
	e.published = e.db.NewSnapshot()
	err := previous.Close()
	e.viewMu.Unlock()
	return err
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

// Scoped adapters borrow the engine. A root joins operations, closes Pebble,
// then releases its native lock. Cached low-level opens each release one hold.
func (s *AuthoredStore) Close() error {
	if !s.root {
		return nil
	}
	authoredCacheMu.Lock()
	if authoredCache[s.dir] == s {
		s.holders--
		if s.holders > 0 {
			authoredCacheMu.Unlock()
			return nil
		}
		delete(authoredCache, s.dir)
	}
	authoredCacheMu.Unlock()
	s.engine.mu.Lock()
	defer s.engine.mu.Unlock()
	if s.engine.closed {
		return nil
	}
	s.engine.closed = true
	return errors.Join(s.engine.point("before_close"), s.engine.published.Close(), s.engine.db.Close(), s.engine.lock.Close())
}

func authoredDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func authoredDigestValid(digest string) bool {
	raw, err := hex.DecodeString(digest)
	return err == nil && len(raw) == sha256.Size && strings.ToLower(digest) == digest
}
func readAuthoredFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxAuthoredFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxAuthoredFileBytes {
		return nil, fmt.Errorf("authored file exceeds %d bytes: %w", maxAuthoredFileBytes, ErrAuthoredInvalid)
	}
	return raw, nil
}
func syncAuthoredDirectory(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}
