package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/storage"
)

type catalog struct {
	identity            *storeIdentity
	primary             *store
	generations         map[int64]*generationEntry // guarded by mu
	generationHighWater int64
	payloadBuilds       map[string]*generationEntry // exact named request identity, guarded by mu
	generationRecords   atomic.Pointer[map[string]catalogRecord]

	adoptions    dedicatedAdoptionObservers
	observations nativeCheckoutObservations // guarded by mu

	validationMu   sync.Mutex
	validatedSeals map[sealedReference]struct{}

	proofMu          sync.Mutex                          // independent of payload validation; never held over file I/O
	attachmentProofs map[string]contractAttachmentRecord // at most one read body, guarded by proofMu
	verifiedProofs   map[string]contractAttachmentRecord // verified compact headers, guarded by proofMu
	proofFlights     map[string]*attachmentProofFlight   // one validation per in-flight digest

	mapMu       sync.Mutex // serializes physical maps, not publication selection
	mu          sync.Mutex // publication, pin selection and later cleanup share this exclusion
	root        string
	incarnation string
	lock        io.Closer
	alive       atomic.Bool
	opts        catalogOptions
	uncertain   bool
	pointer     currentPointer
	manifest    catalogManifest
	history     catalogHistoryState
	builds      map[string]*buildAttempt
	flights     map[int64]*payloadBuildFlightState // process-local writer leases, guarded by mu
	mapped      map[string]*store
	pins        map[string]int
}

func openCatalog(root string, opts catalogOptions) (*catalog, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, fail(ioFailure, "open", versionRef{}, err)
	}

	if err := supportedFilesystem(root); err != nil {
		return nil, fail(unsupported, "open", versionRef{}, err)
	}
	lock, err := lockStore(filepath.Join(root, "OWNER"))
	if err != nil {
		return nil, fail(staleOwner, "open", versionRef{}, err)
	}
	c := &catalog{identity: newStoreIdentity(), generations: map[int64]*generationEntry{}, root: root, lock: lock, opts: opts, builds: map[string]*buildAttempt{}, mapped: map[string]*store{}, pins: map[string]int{}}
	c.incarnation, err = randomToken()
	if err == nil {
		for _, dir := range []string{"builds", "objects", "catalog"} {
			if err = os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
				break
			}
		}
	}
	if err == nil {
		err = syncDirectory(root)
	}
	if err == nil {
		err = c.recoverPointer(context.Background())
	}
	if err == nil {
		err = c.loadGenerationIdentities()
	}
	if err == nil {
		c.history.ready = true
		c.identity.writeMu.Lock()
		c.mu.Lock()
		err = c.collectCatalogHistory()
		c.mu.Unlock()
		c.identity.writeMu.Unlock()
	}
	if err == nil {
		c.primary, err = openBase(filepath.Join(root, "primary"))
		if err == nil {
			c.bindGeneration(c.primary, 0)
			c.primary.admit = func() error {
				if !c.alive.Load() {
					return fail(staleOwner, "primary write", versionRef{}, storage.ErrCatalogStaleGuard)
				}
				return nil
			}
		}
	}
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	c.alive.Store(true)
	return c, nil
}
func (c *catalog) check(operation string) error {
	if !c.alive.Load() {
		return fail(staleOwner, operation, versionRef{}, errors.New("store incarnation is closed"))
	}
	if c.uncertain {
		return fail(indeterminate, operation, versionRef{}, errors.New("recover the current pointer before admitting work"))
	}
	return nil
}

type faultStop struct{ error }

func (e *faultStop) Unwrap() error { return e.error }

func (c *catalog) point(name string) error {
	if c.opts.faultHook != nil {
		if err := c.opts.faultHook(name); err != nil {
			return &faultStop{err}
		}
	}
	return nil
}
func (c *catalog) Close() error {
	c.identity.writeMu.Lock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.flights) != 0 {
		c.identity.writeMu.Unlock()
		return fail(retained, "close", versionRef{}, storage.ErrPayloadGenerationInUse)
	}
	for _, count := range c.pins {
		if count != 0 {
			c.identity.writeMu.Unlock()
			return fail(retained, "close", versionRef{}, storage.ErrPayloadGenerationInUse)
		}
	}
	for _, count := range c.history.pins {
		if count != 0 {
			c.identity.writeMu.Unlock()
			return fail(retained, "close", versionRef{}, storage.ErrPayloadGenerationInUse)
		}
	}
	if !c.alive.Swap(false) {
		c.identity.writeMu.Unlock()
		return nil
	}
	// Do not hold the gate while joining reader callbacks that may write.
	c.identity.writeMu.Unlock()
	err := c.primary.Close()
	for _, b := range c.builds {
		b.claim.Store(nil)
		err = errors.Join(err, b.payload.Close())
	}
	c.mapMu.Lock()
	for _, s := range c.mapped {
		err = errors.Join(err, s.Close())
	}
	c.mapMu.Unlock()
	return errors.Join(err, c.lock.Close())
}
func (c *catalog) recoverPointer(ctx context.Context) error {
	var pointer currentPointer
	pointerPath, err := c.ownedPath("current")
	if err == nil {
		_, err = readJSON(pointerPath, &pointer)
	}
	if errors.Is(err, os.ErrNotExist) {
		// Absence may mean an empty store, never a silently lost publication.
		entries, listErr := os.ReadDir(filepath.Join(c.root, "catalog"))
		if listErr != nil {
			return fail(ioFailure, "recover", versionRef{}, listErr)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".json") {
				return fail(corruptPayload, "recover", versionRef{}, errors.New("current pointer is missing; retained catalog objects need recovery"))
			}
		}
		if c.pointer.Active != "" {
			return fail(corruptPayload, "recover", versionRef{}, errors.New("current pointer is missing"))
		}
		if err := syncDirectory(filepath.Dir(c.root)); err != nil {
			return fail(ioFailure, "initialize", versionRef{}, err)
		}
		pointer = currentPointer{Format: catalogFormat}
		pointer.Checksum = pointerChecksum(pointer)
		raw, _ := json.Marshal(pointer) // all empty-pointer fields have JSON-native types
		name := ".pointer-initialize-" + c.incarnation
		if err := c.writeObject(c.root, name, raw, "pointer_write", "pointer_sync"); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(c.root, name), filepath.Join(c.root, "current")); err != nil {
			return fail(indeterminate, "initialize", versionRef{}, err)
		}
		if err := c.point("pointer_replace"); err != nil {
			return fail(indeterminate, "initialize", versionRef{}, err)
		}
		if err := syncDirectory(c.root); err != nil {
			return fail(indeterminate, "initialize", versionRef{}, err)
		}
		if err := c.point("pointer_parent_sync"); err != nil {
			return fail(indeterminate, "initialize", versionRef{}, err)
		}
		c.pointer, c.manifest, c.uncertain = pointer, emptyManifest(), false
		c.installHistorySnapshot("", &catalogHistorySnapshot{pages: map[string]bool{}, encoding: newHistoryEncoding()}, true)
		c.installContractHistory()
		c.installGenerationRecords()
		return nil
	}
	if err != nil {
		return fail(corruptPayload, "recover", versionRef{}, err)
	}
	if pointer.Format != catalogFormat {
		return fail(unsupported, "recover", versionRef{}, errors.New("unsupported pointer format"))
	}
	if pointer.Active == "" && pointer.Checksum == pointerChecksum(pointer) && pointer.Checksum == pointerChecksum(currentPointer{Format: catalogFormat}) {
		// The durable empty publication precedes every private build. Catalog
		// objects left by a stopped first publish remain unrouted orphans.
		if err := syncDirectory(c.root); err != nil {
			return fail(indeterminate, "recover", versionRef{}, err)
		}
		c.pointer, c.manifest, c.uncertain = pointer, emptyManifest(), false
		c.installHistorySnapshot("", &catalogHistorySnapshot{pages: map[string]bool{}, encoding: newHistoryEncoding()}, true)
		c.installContractHistory()
		c.installGenerationRecords()
		return nil
	}
	if !validDigest(pointer.Active) || pointer.Previous != "" && !validDigest(pointer.Previous) || pointer.Checksum != pointerChecksum(pointer) {
		return fail(corruptPayload, "recover", versionRef{}, errors.New("invalid pointer digest"))
	}
	path := filepath.Join(c.root, "catalog", pointer.Active+".json")
	var manifest catalogManifest
	raw, historySnapshot, err := c.readCatalogManifestSnapshot(path, &manifest)
	if err != nil {
		var failure *lifecycleError
		if errors.As(err, &failure) && failure.Kind == resourceCap {
			return err
		}
		var damaged *damagedObject
		if !errors.As(err, &damaged) && !damagedJSON(raw, pointer.Active, err) {
			return fail(corruptPayload, "recover", versionRef{}, err)
		}
		return c.recoverPrevious(ctx, pointer, fail(corruptPayload, "recover", versionRef{}, err))
	}
	if digest(raw) != pointer.Active {
		return c.recoverPrevious(ctx, pointer, fail(corruptPayload, "recover", versionRef{}, errors.New("manifest digest mismatch")))
	}
	if err = validateManifest(manifest); err != nil {
		return err
	}
	witness, ok := manifest.Operations[pointer.Witness.Operation]
	witnessRaw, _ := json.Marshal(witness)
	pointerRaw, _ := json.Marshal(pointer.Witness)
	if !ok || !bytes.Equal(witnessRaw, pointerRaw) || manifest.Predecessor != pointer.Previous || witness.Epoch != manifest.Epoch {
		return fail(corruptPayload, "recover", versionRef{}, errors.New("pointer witness does not select the manifest"))
	}
	// Attachment-only payloads and proofs stay lazy. Selected logical and
	// native route roots must form one complete publication before admission.
	if err = c.validateRecoverySelection(manifest); err != nil {
		var damaged *damagedObject
		if errors.As(err, &damaged) {
			return c.recoverPrevious(ctx, pointer, err)
		}
		return err
	}
	// Reconciliation confirms the observed complete pointer; it never rolls it back.
	if err = syncDirectory(c.root); err != nil {
		return fail(indeterminate, "recover", versionRef{}, err)
	}
	if pointer.Witness.RecoveredFrom != "" && c.pointer.Active != pointer.Active {
		slog.Warn("store_pebble selected recovered publication; derived data may be stale", "suspect_manifest", pointer.Witness.RecoveredFrom, "recovered_manifest", pointer.Witness.PublicationDigest)
	}
	c.pointer, c.manifest, c.uncertain = pointer, manifest, false
	c.installHistorySnapshot(pointer.Active, historySnapshot, true)
	c.installContractHistory()
	c.installGenerationRecords()
	return nil
}
func (c *catalog) Recover(ctx context.Context) error {
	if err := contextError(ctx, "recover", versionRef{}); err != nil {
		return err
	}
	c.identity.writeMu.Lock()
	defer c.identity.writeMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.alive.Load() {
		return fail(staleOwner, "recover", versionRef{}, errors.New("store incarnation is closed"))
	}
	c.uncertain = true
	if err := c.recoverPointer(ctx); err != nil {
		return err
	}
	if err := c.collectCatalogHistory(); err != nil {
		c.uncertain = true
		return fail(indeterminate, "collect recovered catalog history", versionRef{}, err)
	}
	return nil
}
