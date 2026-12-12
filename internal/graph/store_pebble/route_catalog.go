package store_pebble

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/cockroachdb/pebble/v2"
)

// routeCatalog is the store-level switch. LiveRoute opens it and pins both
// heads through the switch; the daemon owns the route's lifetime.
type routeCatalog struct {
	db     *pebble.DB
	set    func([]byte, []byte, *pebble.WriteOptions) error
	mu     sync.Mutex // serializes catalog read/check/write
	ingest sync.Locker
}

type routeLocator struct {
	Lease, Directory string
}

const maxRoutePathBytes = 4096

func (r routeLocator) valid() bool {
	return ValidateIncarnation(r.Lease) == nil && len(r.Directory) <= maxRoutePathBytes &&
		utf8.ValidString(r.Directory) && !strings.ContainsRune(r.Directory, 0) &&
		filepath.IsAbs(r.Directory) && filepath.Clean(r.Directory) == r.Directory
}

func (r routeLocator) conflicts(other routeLocator) bool {
	return r.Lease == other.Lease || r.Directory == other.Directory
}

type routeCheckout struct {
	Identity           *RouteCheckoutIdentity `json:",omitempty"`
	Incarnation        string
	Serving, Candidate routeLocator
	Publication        LocalPublicationRecord
	Retained           routeCheckpoint
	LastGood           bool
}

type routeCheckpoint struct {
	Locator     routeLocator
	Publication LocalPublicationRecord
}

func openRouteCatalog(path string) (*routeCatalog, error) {
	db, err := pebble.Open(path, headOptions())
	if err != nil {
		return nil, err
	}
	return &routeCatalog{db: db, set: db.Set, ingest: &ingestMu}, nil
}

func (c *routeCatalog) Close() error { return c.db.Close() }

func routeCatalogKey(checkout string) []byte {
	return keyStrings([]byte{'r'}, checkout)
}

func (c *routeCatalog) lookup(checkout string) (routeCheckout, error) {
	if checkout == "" || len(checkout) > maxRoutePathBytes {
		return routeCheckout{}, invalid("catalog checkout key")
	}
	return pendingGet(c.db, routeCatalogKey(checkout), func(raw []byte) (routeCheckout, error) {
		var row routeCheckout
		if len(raw) > 16*maxRoutePathBytes {
			return row, invalid("catalog route row size")
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return routeCheckout{}, fmt.Errorf("decode catalog route: %w", err)
		}
		var zero routeLocator
		if ValidateIncarnation(row.Incarnation) != nil ||
			(row.Candidate != zero && !row.Candidate.valid()) ||
			(row.Serving != zero && (!row.Serving.valid() || row.Publication.Incarnation != row.Incarnation || row.Publication.WitnessDigest == (HeadDigest{}))) ||
			(row.Serving == zero && (row.Publication != (LocalPublicationRecord{}) || row.LastGood)) ||
			(row.Candidate != zero && row.Candidate.conflicts(row.Serving)) ||
			(row.Retained.Locator == zero && row.Retained.Publication != (LocalPublicationRecord{})) ||
			(row.Retained.Locator != zero && (!row.Retained.Locator.valid() || row.Serving == zero ||
				row.Retained.Publication.Incarnation != row.Incarnation || row.Retained.Publication.WitnessDigest == (HeadDigest{}) ||
				row.Retained.Locator.conflicts(row.Serving) || row.Retained.Locator.conflicts(row.Candidate))) {
			return routeCheckout{}, invalid("catalog route row")
		}
		return row, nil
	})
}

func (c *routeCatalog) save(ctx context.Context, checkout string, row routeCheckout) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return c.set(routeCatalogKey(checkout), raw, pebble.Sync)
}

// initCheckout stands in for the future track transaction. It never replaces
// an existing checkout; registering a candidate cannot create one.
func (c *routeCatalog) initCheckout(ctx context.Context, checkout, incarnation string) error {
	if err := ValidateIncarnation(incarnation); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	row, err := c.lookup(checkout)
	if err != nil {
		return err
	}
	if row.Incarnation != "" {
		return ErrStaleBase
	}
	return c.save(ctx, checkout, routeCheckout{Incarnation: incarnation})
}

// registerCandidate records the owner-supplied locator before building. A
// replacement registration fences the earlier lease even at the same stage.
func (c *routeCatalog) registerCandidate(ctx context.Context, checkout, incarnation string, expected, candidate routeLocator) error {
	if !candidate.valid() {
		return invalid("catalog candidate locator")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	row, err := c.lookup(checkout)
	if err != nil {
		return err
	}
	if row.Incarnation == "" || row.Incarnation != incarnation || row.Serving != expected ||
		candidate.conflicts(row.Serving) || candidate.conflicts(row.Candidate) || candidate.conflicts(row.Retained.Locator) {
		return ErrStaleBase
	}
	row.Candidate = candidate
	return c.save(ctx, checkout, row)
}

// switchHead selects an already ingested, registered head in one synced write.
// The serving locator and exact publication commit together. A failed write
// needs readback before any further action.
func (c *routeCatalog) switchHead(ctx context.Context, checkout, incarnation string, expected, candidate routeLocator, prior, next *Head, publication LocalPublicationRecord) error {
	return c.switchCheckedHead(ctx, checkout, incarnation, expected, candidate, prior, next, publication, nil)
}

// beforeWrite runs with both the catalog and ingest locks held, after the
// prior and candidate have been checked and the new row is ready to write.
func (c *routeCatalog) switchCheckedHead(ctx context.Context, checkout, incarnation string, expected, candidate routeLocator, prior, next *Head, publication LocalPublicationRecord, beforeWrite func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	row, err := c.lookup(checkout)
	if err != nil {
		return err
	}
	if row.Incarnation == "" || row.Incarnation != incarnation || row.Serving != expected ||
		!candidate.valid() || row.Candidate != candidate || publication.Incarnation != incarnation ||
		!headMatchesLocator(next, incarnation, candidate) ||
		((prior == nil) != (expected == (routeLocator{}))) ||
		(prior != nil && !headMatchesLocator(prior, incarnation, expected)) {
		return ErrStaleBase
	}
	// No ingest may move the witnesses between these reads and the synced
	// catalog write. Head ingests never take the catalog lock.
	c.ingest.Lock()
	defer c.ingest.Unlock()
	w, digest, err := next.currentWitness()
	if err != nil {
		return err
	}
	if w.Stage == 0 {
		return ErrNotPublished
	}
	if w.Profile != next.profile || digest != publication.WitnessDigest || w.Version() != publication.Version {
		return ErrStaleBase
	}
	if prior != nil {
		old, _, err := prior.currentWitness()
		if err != nil {
			return err
		}
		if old.Stage == 0 {
			return ErrNotPublished
		}
		if old.Profile != prior.profile {
			return ErrStaleBase
		}
		if w.Stage.rank() < old.Stage.rank() {
			return ErrStageOrder
		}
		if !w.CoversRelationsAtLeast(old) || (old.Contracts != nil && w.Contracts == nil) {
			return ErrCoverageRegression
		}
	}
	row.Serving, row.Candidate, row.Publication = candidate, routeLocator{}, publication
	row.LastGood = false
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.set(routeCatalogKey(checkout), raw, pebble.Sync); err != nil {
		return &routeSwitchWriteError{err}
	}
	return nil
}

// A failed synced write does not prove that the candidate was unselected.
type routeSwitchWriteError struct{ error }

func (e *routeSwitchWriteError) Unwrap() error { return e.error }

func headMatchesLocator(h *Head, incarnation string, locator routeLocator) bool {
	return h != nil && h.incarnation == incarnation && h.directory == locator.Directory
}
