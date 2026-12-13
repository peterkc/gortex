package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/google/uuid"
	"github.com/zeebo/blake3"
)

// RouteCheckoutIdentity is the approved canonical checkout and observed Git identity.
type RouteCheckoutIdentity struct{ Root, Ref, Commit string }

// RouteOffer accepts one stage for the activation and locator captured at launch.
// The owner calls retain and ACK (in that order) within the same write fence.
type RouteOffer func(ctx context.Context, tables StageTables, retain, ack func() error) error

// RouteWorker runs and joins the child in the reserved head directory. The
// incarnation supplied to the child is the persistent storage identity.
type RouteWorker func(ctx context.Context, headDir, incarnation string, offer RouteOffer) error

// LiveRoute owns one private Full checkout. Writer serializes storage effects;
// mu orders their admission with revocation and never protects file I/O.
// Do not call the owner while holding a daemon routing lock.
type LiveRoute struct {
	identity     RouteCheckoutIdentity
	owner        routeOwner
	verifyFrozen func(context.Context, string, Witness) error

	writer sync.Locker // storage writes and handle ownership
	heads  map[string]*liveRouteHead
	stop   sync.Once
	joined sync.WaitGroup // starts, reader leases, and in-progress disable releases

	mu      sync.Mutex
	closed  bool
	err     error // close errors
	active  *routeActivation
	serving *liveRouteHead
	refusal error
}

// A pointer to a nonempty allocation is a fresh, process-local token. The
// offer holds it alive across disable and re-enable; it is never persisted.
type routeActivation struct{ cancel context.CancelFunc }

type liveRouteHead struct {
	head *Head
	refs int // owner and reader references, under mu
}

// OpenLiveRoute opens the private catalog; it does not yet select a head.
func OpenLiveRoute(dir string, identity RouteCheckoutIdentity, verifyFrozen func(context.Context, string, Witness) error) (*LiveRoute, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.ErrUnsupported
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !filepath.IsAbs(identity.Root) ||
		filepath.Clean(identity.Root) != identity.Root || identity.Ref == "" || identity.Commit == "" || verifyFrozen == nil {
		return nil, invalid("private route directory, checkout identity or frozen-input verifier")
	}
	catalog, err := openRouteCatalog(filepath.Join(dir, "catalog"))
	if err != nil {
		return nil, err
	}
	return &LiveRoute{
		identity: identity, verifyFrozen: verifyFrozen, writer: new(sync.Mutex), heads: make(map[string]*liveRouteHead),
		owner: routeOwner{catalog: catalog, checkout: identity.Root, root: dir, profile: FullProfile},
	}, nil
}

// Start enables the route, checks persisted data, then captures current inputs.
// Capture calls decide once while it owns the input lease. Start returns after
// the worker (if any) is reaped. Pin refuses until a current publication is
// verified or switched. After a known successful switch, worker and capture
// cleanup faults are returned as a diagnostic, not a publication failure.
// observe must use local, bounded reads and must not re-enter the route or
// ingest APIs: the final call runs with the process-wide ingest lock held.
func (r *LiveRoute) Start(ctx context.Context, observe func(context.Context) (RouteCheckoutIdentity, error),
	capture func(context.Context, func(Witness, RouteWorker) error) error,
) (diagnostic, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	activation := &routeActivation{cancel: cancel}
	if err := r.enable(ctx, activation); err != nil {
		return nil, err
	}
	defer r.joined.Done()
	var currentReady, switched bool
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.active != activation {
			if !switched {
				err = errors.Join(ErrStaleBase, err)
			}
			return
		}
		if !currentReady {
			r.refusal = err
		}
	}()
	if err := r.observe(ctx, observe); err != nil {
		return nil, err
	}
	checked, err := r.recoverLive(ctx, activation)
	if err != nil {
		return nil, err
	}
	var decided, stale bool
	var decideErr error
	err = capture(ctx, func(current Witness, run RouteWorker) (err error) {
		defer func() {
			if decideErr == nil {
				decideErr = err
			} else if err != nil {
				decideErr = errors.Join(decideErr, err)
			}
		}()
		if decided {
			return ErrStaleBase
		}
		decided = true
		if err := r.observe(ctx, observe); err != nil {
			return err
		}
		if current.Profile != FullProfile {
			return ErrStaleBase
		}
		if reusableRoute(checked) && current.Version() == checked.Version() && current.FrozenInputs == checked.FrozenInputs {
			return nil
		}
		stale = checked.Stage != 0
		currentReady, switched, err = r.runCandidate(ctx, activation, observe, current, run, stale)
		if switched {
			diagnostic = err
			return nil
		}
		return err
	})
	if decideErr != nil && !errors.Is(err, decideErr) {
		err = errors.Join(err, decideErr)
	}
	if switched {
		return errors.Join(diagnostic, err), nil
	}
	if err != nil && stale {
		return nil, errors.Join(ErrStaleBase, err)
	}
	if err == nil && !decided {
		if checked.Stage != 0 {
			return nil, ErrStaleBase
		}
		return nil, ErrNotPublished
	}
	return nil, err
}

func (r *LiveRoute) enable(ctx context.Context, activation *routeActivation) error {
	r.writer.Lock()
	defer r.writer.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.closed || r.active != nil {
		return ErrStaleBase
	}
	r.joined.Add(1)
	r.active, r.refusal = activation, ErrStaleBase
	return nil
}

// admit is called with writer held. The effect may finish after revocation,
// but no later effect can join it without passing this check again.
func (r *LiveRoute) admit(ctx context.Context, activation *routeActivation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checkActivation(ctx, activation)
}

// checkActivation requires mu.
func (r *LiveRoute) checkActivation(ctx context.Context, activation *routeActivation) error {
	if r.active != activation {
		return ErrStaleBase
	}
	return ctx.Err()
}

func (r *LiveRoute) observe(ctx context.Context, observe func(context.Context) (RouteCheckoutIdentity, error)) error {
	observed, err := observe(ctx)
	if err != nil {
		return err
	}
	if observed != r.identity {
		return ErrStaleBase
	}
	return ctx.Err()
}

func (r *LiveRoute) recoverLive(ctx context.Context, activation *routeActivation) (Witness, error) {
	r.writer.Lock()
	defer r.writer.Unlock()
	if err := r.admit(ctx, activation); err != nil {
		return Witness{}, err
	}
	o := &r.owner
	row, err := o.catalog.lookup(o.checkout)
	if err != nil {
		return Witness{}, err
	}
	if row.Incarnation == "" {
		id, err := uuid.NewV7()
		if err != nil {
			return Witness{}, err
		}
		row = routeCheckout{Incarnation: id.String(), Identity: &r.identity}
		if err := r.admit(ctx, activation); err != nil {
			return Witness{}, err
		}
		if err := o.catalog.save(ctx, o.checkout, row); err != nil {
			return Witness{}, err
		}
	}
	if row.Identity == nil || *row.Identity != r.identity {
		return Witness{}, ErrStaleBase
	}
	o.incarnation = row.Incarnation
	row, err = o.lookup()
	if err != nil {
		return Witness{}, err
	}
	if row.Serving == (routeLocator{}) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := r.checkActivation(ctx, activation); err != nil {
			return Witness{}, err
		}
		r.refusal = nil
		return Witness{}, nil
	}
	held := r.heads[row.Serving.Directory]
	var head *Head
	if held != nil {
		head = held.head
	} else {
		head, _, err = o.openExistingHead(row.Serving)
		if err != nil {
			return Witness{}, err
		}
	}
	w, err := r.checkPublication(ctx, head, row.Publication)
	if err == nil && !r.setServing(activation, r.routeHead(head), false) {
		err = ErrStaleBase
	}
	if err != nil {
		if held == nil {
			err = errors.Join(err, head.Close())
		}
		return Witness{}, err
	}
	return w, nil
}

func (r *LiveRoute) runCandidate(ctx context.Context, activation *routeActivation,
	observe func(context.Context) (RouteCheckoutIdentity, error), current Witness, run RouteWorker, stale bool,
) (ready, switched bool, err error) {
	b, prior, err := r.reserve(ctx, activation, current, stale)
	if err != nil {
		return false, false, err
	}
	var selected *liveRouteHead
	var uncertain bool
	install := func() {
		selected = &liveRouteHead{head: b.head, refs: 1} // through worker exit
		r.heads[b.head.directory] = selected
		r.setServing(activation, selected, true)
		b.head = nil
	}
	defer func() {
		r.writer.Lock()
		defer r.writer.Unlock()
		r.dropLocked(prior)
		r.dropLocked(selected)
		if b.head == nil {
			return // the serving route took the handle
		}
		if r.admit(context.WithoutCancel(ctx), activation) != nil || uncertain {
			err = errors.Join(err, b.head.Close())
			b.head = nil
			return
		}
		err = b.failBuild(ctx, err)
	}()
	err = run(ctx, b.locator.Directory, b.head.incarnation, func(ctx context.Context, tables StageTables, retain, ack func() error) error {
		identityErr := r.observe(ctx, observe)
		r.writer.Lock()
		defer r.writer.Unlock()
		if err := r.admit(ctx, activation); err != nil {
			return err
		}
		if b.head == nil || uncertain {
			return ErrStaleBase
		}
		if identityErr != nil {
			return identityErr
		}
		if err := retain(); err != nil {
			return err
		}
		if err := r.admit(ctx, activation); err != nil {
			return err
		}
		err := b.publish(ctx, tables, func(receipt LocalPublicationRecord) error {
			_, err := r.checkPublication(ctx, b.head, receipt)
			return err
		}, func() error {
			if err := r.observe(ctx, observe); err != nil {
				return err
			}
			return r.admit(ctx, activation)
		})
		if err != nil {
			var writeErr *routeSwitchWriteError
			uncertain = errors.As(err, &writeErr)
			if uncertain {
				current, verifyErr := r.checkSwitchReadback(ctx, b)
				if current {
					install()
				}
				err = errors.Join(err, verifyErr)
			}
			return err
		}
		if tables.Witness.Stage == StageSearch {
			switched = true
			install()
		}
		if err := r.admit(ctx, activation); err != nil {
			return err
		}
		return ack()
	})
	r.writer.Lock()
	defer r.writer.Unlock()
	if !switched && err == nil {
		err = ErrNotPublished
	}
	return selected != nil, switched, err
}

// The writer stays held across readback and the usual publication checks. A
// verified prior remains stale; a verified current head can serve, but an
// uncertain CAS is still an error to Start and is never ACKed or rolled back.
func (r *LiveRoute) checkSwitchReadback(ctx context.Context, b *routeBuild) (bool, error) {
	row, err := b.owner.lookup()
	if err != nil {
		return false, err
	}
	switch row.Serving {
	case b.locator:
		_, err := r.checkPublication(ctx, b.head, row.Publication)
		return err == nil, err
	case b.previous:
		if b.prior == nil {
			return false, nil
		}
		_, err := r.checkPublication(ctx, b.prior, row.Publication)
		return false, err
	default:
		return false, ErrStaleBase
	}
}

func (r *LiveRoute) reserve(ctx context.Context, activation *routeActivation, current Witness, stale bool) (*routeBuild, *liveRouteHead, error) {
	r.writer.Lock()
	defer r.writer.Unlock()
	r.mu.Lock()
	if err := r.checkActivation(ctx, activation); err != nil {
		r.mu.Unlock()
		return nil, nil, err
	}
	held := r.serving
	var prior *Head
	if held != nil {
		prior = held.head
	}
	if stale {
		r.refusal = ErrStaleBase
	}
	r.mu.Unlock()
	row, err := r.owner.lookup()
	if err != nil {
		return nil, nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, nil, err
	}
	if err := r.admit(ctx, activation); err != nil {
		return nil, nil, err
	}
	// registerCandidate replaces the reservation in one synced write. It
	// never removes the previous candidate directory; a CAS may have failed
	// after committing, or a revoked worker may still own the handle.
	b, err := r.owner.reserve(ctx, id.String(), prior, current, row)
	if err != nil {
		return nil, nil, err
	}
	if held != nil {
		r.mu.Lock()
		held.refs++
		r.mu.Unlock()
	}
	return b, held, nil
}

// checkPublication streams one snapshot, including families absent from the
// witness. Decode, receipt, isolation coverage and frozen-input proof must all
// agree before this head can be selected.
func (r *LiveRoute) checkPublication(ctx context.Context, head *Head, saved LocalPublicationRecord) (_ Witness, err error) {
	snap := head.OpenSnapshotWithPublicationID()
	defer func() { err = errors.Join(err, snap.ReadError(), snap.Close()) }()
	w, digest, err := snap.PublicationWithDigest()
	if err != nil {
		return Witness{}, err
	}
	if digest != saved.WitnessDigest || w.Version() != saved.Version {
		return Witness{}, ErrStaleBase
	}
	if snap.publicationBinding.id == (PublicationID{}) || snap.publicationBinding.digest != digest {
		return Witness{}, ErrPublicationWitness
	}
	if w.Profile != FullProfile {
		return Witness{}, ErrStaleBase
	}
	if w.Stage.rank() < StageSearch.rank() {
		return Witness{}, &ErrStagePending{Need: StageSearch, Published: w.Stage}
	}
	if !reusableRoute(w) {
		return Witness{}, ErrPublicationWitness
	}
	if err := snap.verifyIsolationCoverage(ctx, w, nil); err != nil {
		return Witness{}, err
	}
	if err := verifyRouteRows(ctx, snap, w.Families); err != nil {
		return Witness{}, err
	}
	if err := r.verifyFrozen(ctx, head.directory, w); err != nil {
		return Witness{}, err
	}
	return w, nil
}

func verifyRouteRows(ctx context.Context, snap *Snapshot, families []FamilyWitness) error {
	hash := blake3.New()
	empty := HeadDigest(blake3.Sum256(nil))
	var current FamilyWitness
	match := func() bool {
		// Some seals declare an empty family, e.g. an empty manifest.
		for len(families) != 0 && families[0].Family < current.Family && families[0].Count == 0 && families[0].Digest == empty {
			families = families[1:]
		}
		return len(families) != 0 && current.Family == families[0].Family &&
			current.Count == families[0].Count && HeadDigest(hash.Sum(nil)) == families[0].Digest
	}
	if err := scan(ctx, snap, nil, func(key, value []byte) (bool, error) {
		if len(key) == 1 && key[0] == familyWitness {
			return true, nil
		}
		if len(key) == 0 {
			return false, invalid("empty route row key")
		}
		if current.Family != key[0] {
			if current.Count != 0 {
				if !match() {
					return false, invalid("route family differs from witness")
				}
				families = families[1:]
			}
			current = FamilyWitness{Family: key[0]}
			hash.Reset()
		}
		writeWitnessRow(hash, key, value)
		current.Count++
		return true, nil
	}); err != nil {
		return err
	}
	if current.Count != 0 {
		if !match() {
			return invalid("route family differs from witness")
		}
		families = families[1:]
	}
	for _, expected := range families {
		if expected.Count != 0 || expected.Digest != empty {
			return invalid("route family differs from witness")
		}
	}
	return nil
}

// Pin requires the caller's fresh checkout observation. The caller closes the
// snapshot before invoking release; release is safe to repeat.
func (r *LiveRoute) Pin(observed RouteCheckoutIdentity) (*Snapshot, func(), error) {
	r.mu.Lock()
	if r.active == nil || observed != r.identity {
		r.mu.Unlock()
		return nil, nil, ErrStaleBase
	}
	if r.refusal != nil {
		err := r.refusal
		r.mu.Unlock()
		return nil, nil, err
	}
	h := r.serving
	if h == nil {
		r.mu.Unlock()
		return nil, nil, ErrNotPublished
	}
	h.refs++
	r.joined.Add(1)
	r.mu.Unlock()

	release := sync.OnceFunc(func() {
		r.drop(h)
		r.joined.Done()
	})
	snap := h.head.OpenSnapshotWithPublicationID()
	_, id, err := snap.PublicationWithID()
	if err == nil && id == (PublicationID{}) {
		err = ErrPublicationWitness
	}
	if err != nil {
		err = errors.Join(err, snap.Close())
		release()
		return nil, nil, err
	}
	return snap, release, nil
}

// The caller holds writer when looking up or installing a handle. A head
// detached during I/O cannot re-enter serving state for the revoked token.
func (r *LiveRoute) routeHead(head *Head) *liveRouteHead {
	if held := r.heads[head.directory]; held != nil {
		return held
	}
	return &liveRouteHead{head: head}
}

func (r *LiveRoute) setServing(activation *routeActivation, next *liveRouteHead, ready bool) bool {
	r.mu.Lock()
	if r.active != activation {
		r.mu.Unlock()
		return false
	}
	prior := r.serving
	r.serving = next
	if ready {
		r.refusal = nil
	} else {
		// Recovery verified the head on disk, but capture has not proved it current.
		r.refusal = ErrStaleBase
	}
	next.refs++
	r.mu.Unlock()
	r.heads[next.head.directory] = next
	r.dropLocked(prior)
	return true
}

func (r *LiveRoute) lastRef(head *liveRouteHead) bool {
	if head == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	head.refs--
	return head.refs == 0
}

func (r *LiveRoute) drop(head *liveRouteHead) {
	if r.lastRef(head) {
		r.writer.Lock()
		defer r.writer.Unlock()
		r.closeUnheld(head)
	}
}

func (r *LiveRoute) dropLocked(head *liveRouteHead) {
	if r.lastRef(head) {
		r.closeUnheld(head)
	}
}

// Recheck under writer: a fresh activation can have reused this handle, or
// completed its own release, while the last reader waited for writer.
func (r *LiveRoute) closeUnheld(head *liveRouteHead) {
	r.mu.Lock()
	unheld := head.refs == 0
	r.mu.Unlock()
	if unheld && r.heads[head.head.directory] == head {
		delete(r.heads, head.head.directory)
		if err := head.head.Close(); err != nil {
			r.recordCloseError(fmt.Errorf("close checked route head: %w", err))
		}
	}
}

func (r *LiveRoute) recordCloseError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = errors.Join(r.err, err)
}

func (r *LiveRoute) closeError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Disable closes admission and cancels the worker before waiting for any
// head close. It does not wait for admitted handlers or alter the durable route.
func (r *LiveRoute) Disable() error {
	r.revoke(false)
	return r.closeError()
}

func (r *LiveRoute) revoke(stopping bool) {
	r.mu.Lock()
	if !stopping && r.closed {
		r.mu.Unlock()
		return
	}
	if stopping {
		r.closed = true
	}
	active, head := r.active, r.serving
	r.active, r.serving = nil, nil
	if head != nil && !stopping {
		r.joined.Add(1)
	}
	r.mu.Unlock()
	if active != nil {
		active.cancel()
	}
	r.drop(head)
	if head != nil && !stopping {
		r.joined.Done()
	}
}

// Stop rejects new work and joins every Start and pin before closing the
// catalog. The caller must call it before closing shared stack/state locks.
func (r *LiveRoute) Stop() error {
	r.stop.Do(func() {
		r.revoke(true)
		r.joined.Wait()
		r.writer.Lock()
		defer r.writer.Unlock()
		r.recordCloseError(r.owner.catalog.Close())
	})
	return r.closeError()
}
