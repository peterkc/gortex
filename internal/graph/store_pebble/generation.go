package store_pebble

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// One catalog identity spans the primary corpus and every physical generation.
// A base opened without a catalog has its own identity. IDs are process-local;
// durable numeric generation IDs are a separate, per-catalog namespace.
type storeIdentity struct {
	writeMu writeGate // exact multi-generation reads/publication share the native write boundary

	id           uint64
	revision     atomic.Uint64
	transactions atomic.Int64
	wanted       atomic.Int64

	publishedInputs atomic.Pointer[map[string]bool]

	bulk     *baseCore // native window and observations guarded by writeMu
	counters map[int64]storage.GenerationWriteCounters
	failures map[int64]string
}

var nextStoreIdentity atomic.Uint64

func newStoreIdentity() *storeIdentity {
	id := nextStoreIdentity.Add(1)
	if id == 0 || id >= 1<<63 {
		panic("store_pebble: store identity exhausted")
	}
	return &storeIdentity{id: id | 1<<63}
}

type generationIdentity struct {
	id            int64
	revision      atomic.Uint64
	graphRevision atomic.Uint64
}

type generationEntry struct {
	identity  *generationIdentity
	record    attemptRecord
	attempt   *buildAttempt
	reference sealedReference
}

func newBaseCore(db *pebble.DB, path string) *baseCore {
	return &baseCore{db: db, path: path, identity: newStoreIdentity(), generation: &generationIdentity{}}
}

// loadGenerationIdentities reads only the small durable build records once at
// owner open. It does not map or adopt old private payloads. The retained
// manifest keeps published locators, including versions no longer routed.
func (c *catalog) loadGenerationIdentities() error {
	c.generationHighWater = c.manifest.GenerationHighWater
	for id, reference := range c.manifest.SealedGenerations {
		c.generations[id] = &generationEntry{identity: &generationIdentity{id: id}, reference: reference}
	}
	entries, err := os.ReadDir(filepath.Join(c.root, "builds"))
	if err != nil {
		return fail(ioFailure, "load generations", versionRef{}, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			return fail(corruptPayload, "load generations", versionRef{}, storage.ErrCatalogInvalidValue)
		}
	}
	rows, err := c.native.auxiliaryAttempts()
	if err != nil {
		return fail(ioFailure, "load generations", versionRef{}, err)
	}
	var reservation int64
	_, reservationErr := c.readMetadata("reservation", "", &reservation)
	if reservationErr != nil && !errors.Is(reservationErr, os.ErrNotExist) {
		return fail(corruptPayload, "load generations", versionRef{}, reservationErr)
	}
	if reservation < 0 {
		return fail(corruptPayload, "load generations", versionRef{}, storage.ErrCatalogInvalidValue)
	}
	for _, operationDigest := range slices.Sorted(maps.Keys(rows)) {
		var record attemptRecord
		err := decodeCatalogMetadata(rows[operationDigest], &record)
		if err != nil {
			if incompleteAttempt(err) {
				if err := c.refuseIncompleteAttemptPayload(operationDigest); err != nil {
					return err
				}
				continue // an empty interrupted reservation has no payload authority
			}
			return fail(corruptPayload, "load generations", versionRef{}, err)
		}
		if record.Format != catalogFormat {
			return fail(unsupported, "load generations", versionRef{}, errors.New("unsupported attempt format"))
		}
		raw, err := json.Marshal(record.Request)
		if err != nil {
			return err
		}
		if record.Generation <= 0 || !record.Request.Inputs.Version.valid() || record.Request.Operation == "" || operationDigest != digest([]byte(record.Request.Operation)) || record.InputDigest != digest(raw) || record.Incarnation == "" || record.OwnerToken == "" {
			return fail(corruptPayload, "load generations", record.Request.Inputs.Version, storage.ErrCatalogInvalidValue)
		}
		g := c.generations[record.Generation]
		if g == nil {
			g = &generationEntry{identity: &generationIdentity{id: record.Generation}}
			c.generations[record.Generation] = g
		}
		if g.record.Generation != 0 || g.reference.Generation != 0 && (g.reference.InputDigest != record.InputDigest || g.reference.Version != record.Request.Inputs.Version) {
			return fail(corruptPayload, "load generations", record.Request.Inputs.Version, errors.New("duplicate or mismatched numeric generation"))
		}
		g.record = record
		// Discover an orphan's read-only locator at owner open, not as a side
		// effect of Begin. An invalid optional marker grants no locator; the
		// exact Begin path still reports its retained marker error.
		if g.reference.Generation == 0 {
			var sealed sealedReference
			if _, err := c.readMetadata("sealed", operationDigest, &sealed); err == nil && sealed.Generation == record.Generation && sealed.Version == record.Request.Inputs.Version && sealed.InputDigest == record.InputDigest && validDigest(sealed.Seal) {
				g.reference = sealed
			}
		}
		if err := c.loadPayloadRequest(g); err != nil {
			return err
		}
		c.generationHighWater = max(c.generationHighWater, record.Generation)
	}
	if c.generationHighWater > reservation {
		return fail(corruptPayload, "load generations", versionRef{}, errors.New("incomplete native allocation reservation"))
	}
	c.generationHighWater = max(c.generationHighWater, reservation)
	return nil
}

func (c *catalog) bindGeneration(s *store, id int64) {
	g := c.generations[id]
	if g == nil {
		g = &generationEntry{identity: &generationIdentity{id: id}}
		c.generations[id] = g
	}
	s.identity, s.generation, s.catalog = c.identity, g.identity, c
}

func (s *store) IsNilGenerationHandle() bool       { return s == nil || s.baseCore == nil }
func (s *store) ViewGeneration() int64             { return s.generation.id }
func (s *store) SymbolSearchViewGeneration() int64 { return s.ViewGeneration() }
func (s *store) SymbolSearchCoreKey() any {
	if s.IsNilGenerationHandle() {
		return nil
	}
	return s.identity
}
func (s *store) SharesSymbolSearchCore(other any) bool {
	peer, ok := other.(*store)
	return ok && !s.IsNilGenerationHandle() && !peer.IsNilGenerationHandle() && s.identity == peer.identity
}
func (s *store) Path() string {
	if s.catalog != nil {
		return s.catalog.root
	}
	return s.path
}

// AtGenerationStore returns a native borrowed handle, never the selected base
// as a fallback. Borrowing grants no write authority or independent lifetime.
// A refused lookup returns nil; it is not a payload-write failure.
func (s *store) AtGenerationStore(id int64) graph.Store {
	handle, err := s.generationStore(id)
	if err != nil {
		return nil
	}
	if handle == nil {
		return nil
	}
	return handle
}
func (s *store) AtManagedGenerationStore(id int64) (graph.Store, error) {
	if s.IsNilGenerationHandle() || s.catalog == nil || id <= 0 {
		return nil, fail(invalidInput, "managed generation", versionRef{}, storage.ErrCatalogInvalidValue)
	}
	handle, err := s.generationStore(id)
	if err != nil {
		return nil, err
	}
	if handle == nil {
		return nil, fail(invalidInput, "managed generation", versionRef{}, storage.ErrCatalogNotFound)
	}
	// Every native positive-generation writer already has lifecycle admission
	// at its actual batch. Derivation cannot remove or reopen that restriction.
	return handle, nil
}
func (s *store) generationStore(id int64) (*store, error) {
	if s.IsNilGenerationHandle() || id < 0 {
		return nil, nil
	}
	if s.catalog == nil {
		if id == s.ViewGeneration() {
			return &store{baseCore: s.baseCore, borrowed: true}, nil
		}
		return nil, nil
	}
	c := s.catalog
	c.mu.Lock()
	if id == 0 {
		handle := &store{baseCore: c.primary.baseCore, borrowed: true}
		c.mu.Unlock()
		return handle, nil
	}
	if err := c.check("borrow generation"); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	g := c.generations[id]
	if g == nil {
		c.mu.Unlock()
		return nil, nil
	}
	if g.attempt != nil {
		// The private handle stays valid after S, but its immutable copy is
		// selected once sealed. Neither path can reopen writes.
		if g.attempt.result != nil {
			g.reference = g.attempt.result.reference
		} else {
			handle := &store{baseCore: g.attempt.payload.baseCore, borrowed: true}
			c.mu.Unlock()
			return handle, nil
		}
	}
	reference := g.reference
	if reference.Generation == 0 {
		c.mu.Unlock()
		return nil, fail(staleOwner, "borrow generation", g.record.Request.Inputs.Version, errors.New("prior incarnation's private work requires explicit recovery/adoption"))
	}
	c.pins[reference.Seal]++ // protects mapping from owner Close, not a borrowed lifetime
	c.mu.Unlock()
	payload, err := c.mapGeneration(reference)
	c.mu.Lock()
	c.pins[reference.Seal]--
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &store{baseCore: payload.baseCore, borrowed: true}, nil
}

func (c *catalog) mapGeneration(reference sealedReference) (*store, error) {
	c.mu.Lock()
	g := c.generations[reference.Generation]
	if g == nil {
		g = &generationEntry{identity: &generationIdentity{id: reference.Generation}, reference: reference}
		c.generations[reference.Generation] = g
	}
	identity := g.identity
	c.mu.Unlock()
	c.mapMu.Lock()
	defer c.mapMu.Unlock()
	payload := c.mapped[reference.Seal]
	if payload != nil {
		return payload, nil
	}
	if err := c.validateSeal(reference); err != nil {
		return nil, err
	}
	payload, err := openSealedBase(filepath.Join(c.root, "objects", reference.Seal, "graph"))
	if err != nil {
		return nil, err
	}
	payload.identity, payload.generation, payload.catalog = c.identity, identity, c
	c.mapped[reference.Seal] = payload
	return payload, nil
}

var errIncompleteAttempt = errors.New("incomplete private attempt record; operation cannot be reused or adopted")

func incompleteAttempt(err error) bool {
	var syntax *json.SyntaxError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntax)
}

// A partial temporary file has no identity. Only a synced complete record is
// renamed to attempt.json; Begin never acknowledges an in-place final write.
func writeAttemptRecord(dir string, record attemptRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(raw) > maxCatalogBytes {
		return fail(resourceCap, "write attempt", record.Request.Inputs.Version, errors.New("catalog object exceeds 64 MiB"))
	}
	f, err := os.CreateTemp(dir, ".attempt-")
	if err != nil {
		return err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, "attempt.json")); err != nil {
		return err
	}
	return syncDirectory(dir)
}

// Only a torn reservation without surviving payload can be ignored. Otherwise
// its numeric identity cannot safely be allocated again or inferred from bytes.
func (c *catalog) refuseIncompleteAttemptPayload(operationDigest string) error {
	private := filepath.Join(c.root, "builds", operationDigest, "private")
	if _, err := os.Lstat(private); err == nil {
		return fail(corruptPayload, "load generations", versionRef{}, fmt.Errorf("%w: retained private payload", errIncompleteAttempt))
	} else if !errors.Is(err, os.ErrNotExist) {
		return fail(ioFailure, "load generations", versionRef{}, err)
	}
	objects, err := os.ReadDir(filepath.Join(c.root, "objects"))
	if err != nil {
		return fail(ioFailure, "load generations", versionRef{}, err)
	}
	for _, object := range objects {
		if !object.IsDir() {
			continue
		}
		var seal baseSeal
		_, err := readJSON(filepath.Join(c.root, "objects", object.Name(), "seal.json"), &seal)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fail(corruptPayload, "inspect seal for incomplete attempt", versionRef{}, err)
		}
		if digest([]byte(seal.Attempt.Request.Operation)) == operationDigest {
			return fail(corruptPayload, "load generations", seal.Attempt.Request.Inputs.Version, fmt.Errorf("%w: retained sealed payload", errIncompleteAttempt))
		}
	}
	return nil
}
