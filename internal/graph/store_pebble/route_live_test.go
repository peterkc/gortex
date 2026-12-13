package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
	"github.com/stretchr/testify/require"
)

func liveRouteFixture(t *testing.T) (string, RouteCheckoutIdentity) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the live rebuild route is not supported on Windows")
	}
	return t.TempDir(), RouteCheckoutIdentity{Root: t.TempDir(), Ref: "refs/heads/main", Commit: "abc123"}
}

func openTestLiveRoute(t *testing.T, dir string, identity RouteCheckoutIdentity) *LiveRoute {
	t.Helper()
	route, err := OpenLiveRoute(dir, identity, func(context.Context, string, Witness) error { return nil })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, route.Stop()) })
	return route
}

func startTestLiveRoute(t *testing.T, route *LiveRoute, stages []StageTables) {
	t.Helper()
	observe := liveRouteObservation(route.identity)
	_, err := route.Start(t.Context(), observe, func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, func(ctx context.Context, _ string, incarnation string, offer RouteOffer) error {
			for _, tables := range stages {
				tables.Incarnation = incarnation
				if err := offer(ctx, tables, func() error { return nil }, func() error { return nil }); err != nil {
					return err
				}
			}
			return nil
		})
	})
	require.NoError(t, err)
}

func liveRouteObservation(identity RouteCheckoutIdentity) func(context.Context) (RouteCheckoutIdentity, error) {
	return func(context.Context) (RouteCheckoutIdentity, error) { return identity, nil }
}

func TestLiveRouteRefusesBadCheckedRowsOnRecovery(t *testing.T) {
	for _, fault := range []string{"witness", "row"} {
		t.Run(fault, func(t *testing.T) {
			dir, identity := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, identity)
			stages := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
			startTestLiveRoute(t, route, stages)
			row := ownerTestRow(t, &route.owner)
			h := route.serving.head
			w, _, err := h.ReconcilePublication(nil)
			require.NoError(t, err)
			switch fault {
			case "witness":
				w.Families[0].Digest[0] ^= 1
				encoded, err := encodeWitness(w)
				require.NoError(t, err)
				_, err = decodeWitness(encoded)
				require.NoError(t, err)
				require.NoError(t, h.db.Set(publicationWitnessKey, encoded, pebble.Sync))
				// A decodable witness can even have matching local receipts.
				// The persisted logical families must still be verified.
				_, row.Publication, err = h.ReconcilePublication(nil)
				require.NoError(t, err)
				h.installPublicationID(row.Publication.WitnessDigest)
				require.NoError(t, route.owner.catalog.save(t.Context(), identity.Root, row))
			case "row":
				require.NoError(t, h.db.Set([]byte{w.Families[0].Family, 0}, []byte("unexpected persisted row"), pebble.Sync))
			}
			binding := readPublicationBinding(h.options.FS, h.directory)
			require.NoError(t, route.Stop())

			opened := openTestLiveRoute(t, dir, identity)
			_, err = opened.Start(t.Context(), liveRouteObservation(identity), func(context.Context, func(Witness, RouteWorker) error) error {
				return errors.New("unchecked head reached capture")
			})
			require.ErrorIs(t, err, errInvalidRecord)
			snap, release, readErr := opened.Pin(identity)
			if release != nil {
				defer release()
				defer snap.Close()
			}
			require.ErrorIs(t, readErr, errInvalidRecord)
			require.Nil(t, snap)
			require.Nil(t, release)
			require.Equal(t, row, ownerTestRow(t, &opened.owner))
			require.Equal(t, binding, readPublicationBinding(headOptions().FS, row.Serving.Directory))
		})
	}
}

func TestLiveRouteRevokesOfferBeforeWrites(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, identity)
	observe := liveRouteObservation(identity)
	old := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
	type pendingOffer struct {
		offer            RouteOffer
		dir, incarnation string
	}
	offers := make(chan pendingOffer, 1)
	resume := make(chan struct{})
	t.Cleanup(func() {
		if resume != nil {
			close(resume)
		}
	})
	done := make(chan error, 1)
	barrier := resume
	go func() {
		_, err := route.Start(t.Context(), observe, func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
			return decide(old[0].Witness, func(ctx context.Context, dir, incarnation string, offer RouteOffer) error {
				offers <- pendingOffer{offer, dir, incarnation}
				<-barrier
				return ctx.Err()
			})
		})
		done <- err
	}()
	pending := liveRouteWait(t, offers)
	oldActivation := route.active
	incarnation := ownerTestRow(t, &route.owner).Incarnation
	require.NoError(t, route.Disable())
	current := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
	require.Equal(t, old[0].Witness, current[0].Witness)
	var currentACKs []Stage
	_, err := route.Start(t.Context(), observe, func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(current[0].Witness, liveTestStageWorker(current, func(stage Stage) error {
			currentACKs = append(currentACKs, stage)
			return nil
		}, nil))
	})
	require.NoError(t, err)
	require.NotEmpty(t, currentACKs)
	require.Equal(t, StageManifest, currentACKs[0], "the current activation accepted the same kind of offer")
	require.Equal(t, StageSearch, currentACKs[len(currentACKs)-1])
	require.NotSame(t, oldActivation, route.active, "re-enable must create a new activation")
	row := ownerTestRow(t, &route.owner)
	require.Equal(t, incarnation, row.Incarnation, "re-enable does not untrack the checkout")
	writes := route.owner.catalog.db.Metrics().WAL.BytesWritten
	retained := filepath.Join(pending.dir, "retained")
	var acks int
	manifest := old[0]
	manifest.Incarnation = pending.incarnation
	err = pending.offer(t.Context(), manifest,
		func() error { return os.WriteFile(retained, []byte("must not be retained"), 0o600) },
		func() error { acks++; return nil })
	require.NoFileExists(t, retained, "activation mismatch must reject the old offer before retention")
	require.ErrorIs(t, err, ErrStaleBase)
	for _, file := range manifest.Files {
		require.FileExists(t, filepath.Join(manifest.Dir, file), "stale ingest consumed a table")
	}
	require.Zero(t, acks)
	require.Equal(t, writes, route.owner.catalog.db.Metrics().WAL.BytesWritten)
	require.Equal(t, row, ownerTestRow(t, &route.owner))
	close(resume)
	resume = nil
	require.ErrorIs(t, liveRouteWait(t, done), ErrStaleBase)
	require.Equal(t, row, ownerTestRow(t, &route.owner), "old completion changed new catalog row")
	oldHead, err := OpenHead(pending.dir, pending.incarnation, FullProfile)
	require.NoError(t, err, "the revoked worker did not close its detached head")
	_, _, err = oldHead.ReconcilePublication(nil)
	require.ErrorIs(t, err, ErrNotPublished)
	require.NoError(t, oldHead.Close())
}

func TestLiveRouteDisableDrainsOldPin(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, identity)
	stages := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
	startTestLiveRoute(t, route, stages)
	before := route.serving
	snap, release, err := route.Pin(identity)
	require.NoError(t, err)
	drained := false
	t.Cleanup(func() {
		if !drained {
			_ = snap.Close()
			release()
		}
	})
	w, id, err := snap.PublicationWithID()
	require.NoError(t, err)
	require.NotZero(t, id)
	require.Equal(t, 2, before.refs, "the handler must retain a head reference")
	require.NoError(t, route.Disable())
	_, _, err = route.Pin(identity)
	require.ErrorIs(t, err, ErrStaleBase)
	old, oldID, err := snap.PublicationWithID()
	require.NoError(t, err)
	require.Equal(t, w, old)
	require.Equal(t, id, oldID)
	// The same persistent head is still locked by the old reader. A new
	// activation may reuse this verified handle but must own its own ref.
	_, err = route.Start(t.Context(), liveRouteObservation(identity), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(w, func(context.Context, string, string, RouteOffer) error { return errors.New("unexpected worker") })
	})
	require.NoError(t, err)
	require.Same(t, before, route.serving)
	require.NoError(t, route.Disable())
	require.Equal(t, 1, before.refs, "only the old reader still owns the lease")
	require.NoError(t, snap.Close())
	drained = true
	release()
	release()
	require.Zero(t, before.refs, "release the final reference exactly once")
	require.Empty(t, route.heads)
}

func TestLiveRouteServingLeaseFailureRefuses(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, identity)
	stages := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
	startTestLiveRoute(t, route, stages)
	row := ownerTestRow(t, &route.owner)
	h := route.serving.head
	original := filepath.Join(h.directory, publicationIDFile)
	marker, err := os.ReadFile(original)
	fs := h.options.FS
	var hits int
	h.options.FS = errorfs.Wrap(fs, errorfs.InjectorFunc(func(op errorfs.Op) error {
		if op.Kind == errorfs.OpOpen && op.Path == original {
			hits++
			return errorfs.ErrInjected
		}
		return nil
	}))
	require.NoError(t, err)
	writes := route.owner.catalog.db.Metrics().WAL.BytesWritten
	snap, release, err := route.Pin(identity)
	if release != nil {
		defer release()
		defer snap.Close()
	}
	require.ErrorIs(t, err, ErrPublicationWitness)
	require.Nil(t, snap)
	require.Nil(t, release)
	require.Equal(t, writes, route.owner.catalog.db.Metrics().WAL.BytesWritten)
	require.Equal(t, row, ownerTestRow(t, &route.owner))
	require.Equal(t, 1, hits)
	unchanged, err := os.ReadFile(original)
	require.NoError(t, err)
	require.Equal(t, marker, unchanged)
	w := ownerTestWitness(t, h, stages[len(stages)-1].Witness)
	require.Equal(t, row.Publication, w)
	t.Logf("selected pin refusal: %v; unchanged input %x recipe %x head %x", ErrPublicationWitness, stages[0].Witness.Input, stages[0].Witness.Recipe, w.WitnessDigest)
	h.options.FS = fs
	snap, release, err = route.Pin(identity)
	require.NoError(t, err)
	_, id, err := snap.PublicationWithID()
	require.NoError(t, err)
	require.NotZero(t, id)
	require.NoError(t, snap.Close())
	release()
}

func TestLiveRouteRequeueRefusalPreservesCheckedHead(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, identity)
	stages := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
	startTestLiveRoute(t, route, stages)
	row := ownerTestRow(t, &route.owner)
	binding := readPublicationBinding(headOptions().FS, row.Serving.Directory)
	require.NoError(t, route.Disable())
	var writes, starts int
	fault := errors.New("requeue reservation failed")
	route.owner.catalog.set = func([]byte, []byte, *pebble.WriteOptions) error {
		writes++
		return fault
	}
	old := stages[len(stages)-1].Witness
	next := old
	next.Recipe[0] ^= 1
	_, err := route.Start(t.Context(), liveRouteObservation(identity), func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(next, func(context.Context, string, string, RouteOffer) error { starts++; return nil })
	})
	require.ErrorIs(t, err, ErrStaleBase)
	require.ErrorIs(t, err, fault)
	require.Equal(t, 1, writes, "the reservation fault must be reached")
	require.Zero(t, starts)
	snap, release, readErr := route.Pin(identity)
	require.ErrorIs(t, readErr, ErrStaleBase)
	require.ErrorIs(t, readErr, fault)
	require.Nil(t, snap)
	require.Nil(t, release)
	require.Equal(t, row, ownerTestRow(t, &route.owner))
	require.Equal(t, binding, readPublicationBinding(headOptions().FS, row.Serving.Directory))
	ownerTestWitness(t, route.serving.head, old)
	t.Logf("selected pin refusal: %v; input %x old recipe %x head %x; requested recipe %x, no new head", readErr, old.Input, old.Recipe, binding.id, next.Recipe)
}

func TestLiveRouteAmbiguousSwitchKeepsBothDirectories(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "not-committed"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			dir, identity := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, identity)
			stages := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
			startTestLiveRoute(t, route, stages)
			old := ownerTestRow(t, &route.owner)
			oldID := readPublicationBinding(headOptions().FS, old.Serving.Directory)
			require.NoError(t, route.Disable())
			next := ownerTestStages(t, "package a\nfunc F() { return }\n", StageSearch, nil)
			set := route.owner.catalog.set
			fault := errors.New("switch receipt lost")
			var candidate routeLocator
			var candidateRecord LocalPublicationRecord
			var readback int
			route.verifyFrozen = func(context.Context, string, Witness) error {
				if candidate != (routeLocator{}) {
					readback++
					snap, release, err := route.Pin(identity)
					if release != nil {
						defer release()
						defer snap.Close()
					}
					require.ErrorIs(t, err, ErrStaleBase, "do not serve while resolving the uncertain CAS")
				}
				return nil
			}
			route.owner.catalog.set = func(key, raw []byte, opts *pebble.WriteOptions) error {
				var row routeCheckout
				if err := json.Unmarshal(raw, &row); err != nil {
					return err
				}
				if row.Serving == old.Serving {
					return set(key, raw, opts)
				}
				candidate, candidateRecord = row.Serving, row.Publication
				if committed {
					if err := set(key, raw, opts); err != nil {
						return err
					}
				}
				return fault
			}
			var acks int
			diagnostic, err := route.Start(t.Context(), liveRouteObservation(identity), func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
				return decide(next[0].Witness, func(ctx context.Context, _ string, incarnation string, offer RouteOffer) error {
					for _, tables := range next {
						tables.Incarnation = incarnation
						if err := offer(ctx, tables, func() error { return nil }, func() error { acks++; return nil }); err != nil {
							return err
						}
					}
					return nil
				})
			})
			require.ErrorIs(t, err, fault)
			require.ErrorIs(t, err, ErrStaleBase)
			require.NoError(t, diagnostic, "a verified uncertain write is still a switch failure")
			require.Equal(t, len(next)-1, acks, "do not ACK the ambiguous switch")
			require.NotZero(t, candidate)
			require.DirExists(t, candidate.Directory)
			require.Equal(t, oldID, readPublicationBinding(headOptions().FS, old.Serving.Directory))
			require.Equal(t, 1, readback, "verify the publication named by an uncertain CAS")
			row := ownerTestRow(t, &route.owner)
			snap, release, err := route.Pin(identity)
			if release != nil {
				defer release()
				defer snap.Close()
			}
			if committed {
				require.Equal(t, candidate, row.Serving)
				require.NoError(t, err, "verified current head can serve after readback")
				_, digest, err := snap.PublicationWithDigest()
				require.NoError(t, err)
				require.Equal(t, candidateRecord.WitnessDigest, digest)
			} else {
				require.Equal(t, old.Serving, row.Serving)
				require.Equal(t, candidate, row.Candidate)
				require.ErrorIs(t, err, ErrStaleBase)
				newHead, err := OpenHead(candidate.Directory, old.Incarnation, FullProfile)
				require.NoError(t, err)
				defer func() { require.NoError(t, newHead.Close()) }()
				require.Equal(t, candidateRecord, ownerTestWitness(t, newHead, next[len(next)-1].Witness))
			}
			var oldHead *Head
			if committed {
				oldHead, err = OpenHead(old.Serving.Directory, old.Incarnation, FullProfile)
				require.NoError(t, err)
				defer func() { require.NoError(t, oldHead.Close()) }()
			} else {
				oldHead = route.serving.head
			}
			ownerTestWitness(t, oldHead, stages[len(stages)-1].Witness)
		})
	}
}

func TestLiveRouteKeepsPartialUnselected(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, identity)
	stages := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
	_, err := route.Start(t.Context(), liveRouteObservation(identity), func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, func(ctx context.Context, _ string, incarnation string, offer RouteOffer) error {
			for _, tables := range stages {
				tables.Incarnation = incarnation
				err := offer(ctx, tables, func() error { return nil }, func() error {
					row := ownerTestRow(t, &route.owner)
					if tables.Witness.Stage != StageSearch {
						require.Zero(t, row.Serving, "a partial candidate selected the route")
						require.NotZero(t, row.Candidate)
						require.ErrorIs(t, liveRoutePinRefusal(t, route, identity), ErrNotPublished, "sealed candidate is not a serving publication")
					} else {
						require.NotZero(t, row.Serving)
						require.Zero(t, row.Candidate)
					}
					return nil
				})
				if err != nil {
					return err
				}
			}
			return nil
		})
	})
	require.NoError(t, err)
}

func TestLiveRouteRefusesMovedObservation(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, identity)
	stages := ownerTestStages(t, "package a\nfunc F() {}\n", StageSearch, nil)
	startTestLiveRoute(t, route, stages)
	row := ownerTestRow(t, &route.owner)
	moved := identity
	moved.Commit += "4"
	snap, release, err := route.Pin(moved)
	if release != nil {
		defer release()
		defer snap.Close()
	}
	require.ErrorIs(t, err, ErrStaleBase, "a warm selected route must refuse a moved commit")
	require.Nil(t, snap)
	require.Nil(t, release)
	require.NoError(t, route.Disable())
	_, err = route.Start(t.Context(), liveRouteObservation(moved), func(context.Context, func(Witness, RouteWorker) error) error {
		return errors.New("startup accepted a moved commit")
	})
	require.ErrorIs(t, err, ErrStaleBase, "startup must refuse before capture")
	require.Equal(t, row, ownerTestRow(t, &route.owner))
}

func TestLiveRouteStopJoinsBeforeSharedClose(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	manifest := ownerTestManifest(t, "package a\n")
	synctest.Test(t, func(t *testing.T) {
		// Keep the catalog's WAL sync goroutine in the same bubble as Start's writes.
		route := openTestLiveRoute(t, dir, identity)
		entered, revoked, reap := make(chan struct{}), make(chan struct{}), make(chan struct{})
		joined, sharedClosed := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := route.Start(t.Context(), liveRouteObservation(identity), func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
				return decide(manifest.Witness, func(ctx context.Context, _ string, _ string, _ RouteOffer) error {
					close(entered)
					<-ctx.Done()
					close(revoked)
					<-reap
					return ctx.Err()
				})
			})
			joined <- err
		}()
		<-entered
		row := ownerTestRow(t, &route.owner)
		go func() { sharedClosed <- route.Stop() }()
		<-revoked
		synctest.Wait()
		closedEarly := len(sharedClosed) != 0
		close(reap)
		require.ErrorIs(t, <-joined, ErrStaleBase)
		require.NoError(t, <-sharedClosed)
		require.False(t, closedEarly, "shared close ran before worker reaping")

		// The revoked worker closes its private handle, not the durable row.
		reopened := openTestLiveRoute(t, dir, identity)
		got, err := reopened.owner.catalog.lookup(identity.Root)
		require.NoError(t, err)
		require.Equal(t, row, got)
		h, err := OpenHead(row.Candidate.Directory, got.Incarnation, FullProfile)
		require.NoError(t, err)
		require.NoError(t, h.Close())
	})
}

func liveRouteWait[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("route operation did not reach its barrier")
		var zero T
		return zero
	}
}
