package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	alive       atomic.Bool
	opts        catalogOptions
	uncertain   bool
	pointer     currentPointer
	manifest    catalogManifest
	native      *catalogPebbleAdapter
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
	c := &catalog{identity: newStoreIdentity(), generations: map[int64]*generationEntry{}, root: root, opts: opts, manifest: emptyManifest(), builds: map[string]*buildAttempt{}, mapped: map[string]*store{}, pins: map[string]int{}}
	var err error
	c.incarnation, err = randomToken()
	if err == nil {
		for _, dir := range []string{"builds", "objects", "catalog"} {
			if err = os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
				break
			}
		}
	}
	if err == nil {
		if err = syncDirectory(root); err != nil {
			err = fail(ioFailure, "open", versionRef{}, err)
		}
	}
	if err == nil {
		if err = syncDirectory(filepath.Dir(root)); err != nil {
			err = fail(ioFailure, "open", versionRef{}, err)
		}
	}
	if err == nil {
		err = c.openNativeCatalog()
	}
	if err == nil {
		err = c.loadGenerationIdentities()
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
		if c.native != nil {
			err = errors.Join(err, c.native.close())
		}
		return nil, err
	}
	c.alive.Store(true)
	return c, nil
}
func (c *catalog) check(operation string) error {
	if !c.alive.Load() {
		return fail(staleOwner, operation, versionRef{}, errors.New("store incarnation is closed"))
	}
	if c.uncertain || c.native != nil && c.native.uncertain.Load() {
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
	return errors.Join(err, c.native.close())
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
	if err := c.native.reopen(); err != nil {
		return err
	}
	return c.installNativeSelection()
}
