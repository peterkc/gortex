package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"
)

func runLiveStages(ctx context.Context, route *LiveRoute, observe func(context.Context) (RouteCheckoutIdentity, error), stages []StageTables) error {
	_, err := route.Start(ctx, observe, func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, liveTestStageWorker(stages, nil, nil))
	})
	return err
}

func liveTestStageWorker(stages []StageTables, ack func(Stage) error, wait func() error) RouteWorker {
	return func(ctx context.Context, _ string, incarnation string, offer RouteOffer) error {
		for _, tables := range stages {
			tables.Incarnation = incarnation
			if err := offer(ctx, tables, func() error { return nil }, func() error {
				if ack != nil {
					return ack(tables.Witness.Stage)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if wait != nil {
			return wait()
		}
		return nil
	}
}

// Signal entry before waiting on the real lock. The test holds the lock
// until it makes the competing route transition.
type observedRouteLock struct {
	sync.Locker
	onEntry func()
}

func (l observedRouteLock) Lock() {
	l.onEntry()
	l.Locker.Lock()
}

func TestLiveRouteRevokesDuringStorageIO(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "disable", true: "stop"}[stop], func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			stages := ownerTestStages(t, "package a", StageManifest, nil)
			entered := make(chan context.Context, 1)
			resume := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(unblock)
			build, shutdown := make(chan error, 1), make(chan error, 1)
			var acked atomic.Bool
			go func() {
				_, err := route.Start(t.Context(), liveRouteObservation(id), func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
					return decide(stages[0].Witness, func(ctx context.Context, headDir, incarnation string, offer RouteOffer) error {
						tables := stages[0]
						tables.Incarnation = incarnation
						// Hold an already-admitted offer that has its own transport context.
						return offer(context.WithoutCancel(ctx), tables, func() error {
							if err := os.WriteFile(filepath.Join(headDir, "retained"), []byte("admitted retain"), 0o600); err != nil {
								return err
							}
							entered <- ctx
							<-resume
							return nil
						}, func() error { acked.Store(true); return nil })
					})
				})
				build <- err
			}()
			workerCtx := liveRouteWait(t, entered)
			go func() {
				if stop {
					shutdown <- route.Stop()
					return
				}
				shutdown <- route.Disable()
			}()
			observedCancel := make(chan bool, 1)
			go func() { <-workerCtx.Done(); observedCancel <- true }()
			select {
			case <-observedCancel:
			case <-time.After(10 * time.Second):
				unblock()
				t.Fatal("revocation waited for admitted storage I/O")
			}
			_, _, err := route.Pin(id)
			require.ErrorIs(t, err, ErrStaleBase)
			if stop {
				require.Empty(t, shutdown, "Stop must join the admitted offer")
			}
			unblock()
			require.ErrorIs(t, liveRouteWait(t, build), ErrStaleBase)
			require.NoError(t, liveRouteWait(t, shutdown))
			require.False(t, acked.Load(), "revocation bars effects after the admitted retain")
			for _, file := range stages[0].Files {
				require.FileExists(t, filepath.Join(stages[0].Dir, file), "revocation bars ingest after retain")
			}
		})
	}
}

func TestLiveRouteCanceledQueuedStartCannotActivate(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queued, result := make(chan struct{}), make(chan error, 1)
	var observed int
	writer := route.writer
	writer.Lock()
	unlock := sync.OnceFunc(writer.Unlock)
	defer unlock()
	route.writer = observedRouteLock{writer, sync.OnceFunc(func() { close(queued) })}
	go func() {
		_, err := route.Start(ctx, func(context.Context) (RouteCheckoutIdentity, error) { observed++; return id, nil }, nil)
		result <- err
	}()
	select {
	case <-queued:
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not attempt to acquire writer")
	}
	cancel()
	disabled := make(chan error, 1)
	go func() { disabled <- route.Disable() }()
	select {
	case err := <-disabled:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		unlock()
		<-disabled
		<-result
		t.Fatal("Disable waited for writer while Start was queued")
	}
	unlock()
	require.ErrorIs(t, liveRouteWait(t, result), context.Canceled)
	require.Zero(t, observed, "a canceled queued start entered the activation")
	startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
}

func TestLiveRouteRefusesRefMoveDuringFinalCheck(t *testing.T) {
	dir, id := liveRouteFixture(t)
	var moved atomic.Bool
	var verifyCandidate bool
	entered, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	var priorDir string
	route, err := OpenLiveRoute(dir, id, func(_ context.Context, headDir string, _ Witness) error {
		if verifyCandidate && headDir != priorDir {
			close(entered)
			<-resume
		}
		return nil
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, route.Stop()) })
	t.Cleanup(unblock)
	startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
	old := ownerTestRow(t, &route.owner)
	priorDir = old.Serving.Directory
	require.NoError(t, route.Disable())
	verifyCandidate = true
	observe := func(context.Context) (RouteCheckoutIdentity, error) {
		seen := id
		if moved.Load() {
			seen.Ref = "refs/heads/other"
		}
		return seen, nil
	}
	stages := ownerTestStages(t, "package b", StageSearch, nil)
	result := make(chan error, 1)
	go func() { result <- runLiveStages(t.Context(), route, observe, stages) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("final verification was not reached")
	}
	moved.Store(true)
	unblock()
	require.ErrorIs(t, liveRouteWait(t, result), ErrStaleBase)
	require.Equal(t, old, ownerTestRow(t, &route.owner))
}

func TestLiveRouteSwitchRechecksAfterIngestWait(t *testing.T) {
	for _, change := range []string{"ref", "activation"} {
		t.Run(change, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
			old := ownerTestRow(t, &route.owner)
			require.NoError(t, route.Disable())
			stages := ownerTestStages(t, "package b", StageSearch, nil)
			var moved atomic.Bool
			observe := func(context.Context) (RouteCheckoutIdentity, error) {
				seen := id
				if moved.Load() {
					seen.Ref = "refs/heads/other"
				}
				return seen, nil
			}
			entered, resume := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(unblock)
			route.owner.catalog.ingest = observedRouteLock{&ingestMu, func() { close(entered); <-resume }}
			result := make(chan error, 1)
			go func() {
				_, err := route.Start(t.Context(), observe, func(_ context.Context, decide func(Witness, RouteWorker) error) error {
					return decide(stages[0].Witness, func(ctx context.Context, dir, incarnation string, offer RouteOffer) error {
						return liveTestStageWorker(stages, nil, nil)(ctx, dir, incarnation, func(ctx context.Context, tables StageTables, retain, ack func() error) error {
							return offer(context.WithoutCancel(ctx), tables, retain, ack)
						})
					})
				})
				result <- err
			}()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("switch did not reach the ingest lock")
			}
			if change == "ref" {
				moved.Store(true)
			} else {
				// A non-final release keeps Disable from waiting for writer.
				disabled := make(chan error, 1)
				go func() { disabled <- route.Disable() }()
				select {
				case err := <-disabled:
					require.NoError(t, err)
				case <-time.After(10 * time.Second):
					unblock()
					t.Fatal("Disable did not revoke the offer while it waited to switch")
				}
			}
			unblock()
			err := liveRouteWait(t, result)
			row := ownerTestRow(t, &route.owner)
			require.Equal(t, old.Serving, row.Serving, "revoked switch must preserve the selected locator")
			require.Equal(t, old.Publication, row.Publication)
			require.ErrorIs(t, err, ErrStaleBase)
		})
	}
}

func TestLiveRouteStartOwnsLateDiagnosticsAcrossReenable(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	stages := ownerTestStages(t, "package a", StageSearch, nil)
	workerFault := errors.New("worker exit after switch")
	cleanupFault := errors.New("input lease cleanup after decide")
	unwinding, resume := make(chan error, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(unblock)
	type outcome struct{ diagnostic, err error }
	finished := make(chan outcome, 1)
	go func() {
		diagnostic, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
			unwinding <- decide(stages[0].Witness, liveTestStageWorker(stages, nil, func() error { return workerFault }))
			<-resume
			return cleanupFault
		})
		finished <- outcome{diagnostic, err}
	}()
	require.NoError(t, liveRouteWait(t, unwinding))
	require.NoError(t, route.Disable())
	diagnostic, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, func(context.Context, string, string, RouteOffer) error {
			return errors.New("unchanged reopen started a worker")
		})
	})
	require.NoError(t, err)
	require.NoError(t, diagnostic, "a new start cannot take the prior start's fault")
	unblock()
	result := liveRouteWait(t, finished)
	require.NoError(t, result.err, "capture unwind cannot undo a checked switch")
	require.ErrorIs(t, result.diagnostic, workerFault)
	require.ErrorIs(t, result.diagnostic, cleanupFault)
	snap, release, err := route.Pin(id)
	require.NoError(t, err)
	defer release()
	defer snap.Close()
	_, digest, err := snap.PublicationWithDigest()
	require.NoError(t, err)
	require.Equal(t, ownerTestRow(t, &route.owner).Publication.WitnessDigest, digest)
}

func TestLiveRouteRecoveryChecksReceiptAndBindingSeparately(t *testing.T) {
	for _, fault := range []string{"receipt", "binding"} {
		t.Run(fault, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			stages := ownerTestStages(t, "package a", StageSearch, nil)
			startTestLiveRoute(t, route, stages)
			row := ownerTestRow(t, &route.owner)
			h := route.serving.head
			ownerTestWitness(t, h, stages[len(stages)-1].Witness)
			var want error
			switch fault {
			case "receipt":
				row.Publication.Version[0] ^= 1
				require.NoError(t, route.owner.catalog.save(t.Context(), id.Root, row))
				want = ErrStaleBase
			case "binding":
				binding := readPublicationBinding(h.options.FS, h.directory)
				binding.digest[0] ^= 1
				require.NoError(t, writePublicationBinding(h.options.FS, h.directory, binding))
				want = ErrPublicationWitness
			}
			require.NoError(t, route.Stop())
			opened := openTestLiveRoute(t, dir, id)
			_, err := opened.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
				return errors.New("unchecked publication reached capture")
			})
			if fault == "receipt" {
				require.ErrorIs(t, err, ErrStaleBase)
			} else {
				require.ErrorIs(t, err, ErrPublicationWitness)
			}
			_, _, err = opened.Pin(id)
			require.ErrorIs(t, err, want)
			require.Equal(t, row, ownerTestRow(t, &opened.owner))
		})
	}
}

func TestLiveRouteStopJoinsReader(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
	synctest.Test(t, func(t *testing.T) {
		snap, release, err := route.Pin(id)
		require.NoError(t, err)
		readDone := sync.OnceFunc(func() { _ = snap.Close(); release() })
		defer readDone()
		stopped := make(chan error, 1)
		go func() { stopped <- route.Stop() }()
		synctest.Wait()
		closedEarly := len(stopped) != 0
		lockPath := filepath.Join(dir, "catalog", "LOCK")
		probe, lockErr := vfs.Default.Lock(lockPath)
		if probe != nil {
			_ = probe.Close()
		}
		w, publication, readErr := snap.PublicationWithID()
		readDone()
		require.NoError(t, <-stopped)
		require.False(t, closedEarly, "catalog closed before reader drain")
		require.ErrorContains(t, lockErr, "lock held by current process", "catalog must still own its lock during the reader lease")
		reopened, err := vfs.Default.Lock(lockPath)
		require.NoError(t, err, "catalog lock must be released after reader drain")
		require.NoError(t, reopened.Close())
		require.NoError(t, readErr)
		require.Equal(t, StageSearch, w.Stage)
		require.NotZero(t, publication)
	})
}

func TestLiveRouteNonFinalPinReleaseDoesNotWaitForWriter(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
	snap, release, err := route.Pin(id)
	require.NoError(t, err)
	require.NoError(t, snap.Close())
	route.writer.Lock()
	done := make(chan struct{})
	go func() { release(); close(done) }()
	select {
	case <-done:
		route.writer.Unlock()
	case <-time.After(10 * time.Second):
		route.writer.Unlock()
		<-done
		t.Fatal("non-final release waited for writer")
	}
}

func TestLiveRouteCaptureCannotHideDecisionError(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		require.ErrorIs(t, decide(Witness{Profile: DefaultProfile}, nil), ErrStaleBase)
		return nil
	})
	require.ErrorIs(t, err, ErrStaleBase)
	_, _, err = route.Pin(id)
	require.ErrorIs(t, err, ErrStaleBase)
}

func liveRoutePinRefusal(t *testing.T, route *LiveRoute, observed RouteCheckoutIdentity) error {
	t.Helper()
	snap, release, err := route.Pin(observed)
	if release != nil {
		defer release()
	}
	if snap != nil {
		defer snap.Close()
	}
	require.True(t, snap == nil && release == nil, "refusing Pin must not return a snapshot or release (error: %v)", err)
	return err
}

func TestLiveRoutePinRefusesCaptureWithoutDecision(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{name: "published", want: ErrStaleBase},
		{name: "cold", want: ErrNotPublished},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			if tc.name == "published" {
				startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
				require.NoError(t, route.Stop())
				route = openTestLiveRoute(t, dir, id)
			}
			captured := false
			_, err := route.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
				captured = true
				return nil
			})
			require.True(t, captured, "Start must reach capture")
			require.ErrorIs(t, liveRoutePinRefusal(t, route, id), tc.want, "Pin after Start returns without a capture decision")
			require.ErrorIs(t, err, tc.want, "Start without a capture decision")
		})
	}
}

func TestLiveRouteRefusesSearchCandidateWithoutReusableCoverage(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	stages := ownerTestStages(t, "package a", StageSearch, []string{"python"})
	ackedSearch := false
	_, startErr := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, liveTestStageWorker(stages, func(stage Stage) error {
			ackedSearch = ackedSearch || stage == StageSearch
			return nil
		}, nil))
	})
	pinErr := liveRoutePinRefusal(t, route, id)
	t.Run("start", func(t *testing.T) { require.ErrorIs(t, startErr, ErrPublicationWitness) })
	t.Run("pin", func(t *testing.T) { require.ErrorIs(t, pinErr, ErrPublicationWitness) })
	row := ownerTestRow(t, &route.owner)
	require.Zero(t, row.Serving)
	require.Zero(t, row.Publication)
	require.False(t, ackedSearch, "refused Search candidate must not be ACKed")
}

func TestLiveRoutePinRefusesMissingHandle(t *testing.T) {
	for _, name := range []string{"cold", "re-enable"} {
		t.Run(name, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			if name == "re-enable" {
				// Leave an existing catalog row with no serving locator.
				_, err := route.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
					return ErrStaleBase
				})
				require.ErrorIs(t, err, ErrStaleBase)
				require.Zero(t, ownerTestRow(t, &route.owner).Serving)
				require.NoError(t, route.Disable())
			}
			_, err := route.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
				// Recovery has finished; capture cannot finish while Pin runs here.
				require.ErrorIs(t, liveRoutePinRefusal(t, route, id), ErrNotPublished)
				return nil
			})
			require.ErrorIs(t, err, ErrNotPublished)
		})
	}
}

func TestLiveRouteColdRecoveryRefusal(t *testing.T) {
	for _, name := range []string{"save-error", "canceled-after-save"} {
		t.Run(name, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			activation := &routeActivation{cancel: cancel}
			require.NoError(t, route.enable(ctx, activation))
			defer route.joined.Done()
			t.Run("before-recovery", func(t *testing.T) {
				require.ErrorIs(t, liveRoutePinRefusal(t, route, id), ErrStaleBase)
			})

			want := context.Canceled
			if name == "save-error" {
				want = errors.New("catalog save failed")
			}
			set := route.owner.catalog.set
			route.owner.catalog.set = func(key, raw []byte, opts *pebble.WriteOptions) error {
				if name == "save-error" {
					return want
				}
				// Cancel after the durable write but before recovery can clear the refusal.
				err := set(key, raw, opts)
				cancel()
				return err
			}
			_, err := route.recoverLive(ctx, activation)
			require.ErrorIs(t, err, want)
			// Start stores the returned recovery error as the refusal when it returns.
			require.ErrorIs(t, liveRoutePinRefusal(t, route, id), ErrStaleBase, "Pin during recovery, before Start returns")
		})
	}
}

func TestLiveRouteRecoveryRefusalOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stage    Stage
		deferred []string
	}{
		{name: "manifest", stage: StageManifest},
		{name: "contracts", stage: StageContracts},
		{name: "search-without-reusable-coverage", stage: StageSearch, deferred: []string{"python"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			stages := ownerTestStages(t, "package a", tc.stage, tc.deferred)
			// Record real seals through the owner path that can select partial
			// heads. LiveRoute itself never selects them.
			o := &route.owner
			o.incarnation = testHeadIncarnation
			require.NoError(t, o.catalog.save(ctx, id.Root, routeCheckout{Incarnation: o.incarnation, Identity: &id}))
			b, err := o.reserve(ctx, ownerThirdLease, nil, stages[0].Witness, ownerTestRow(t, o))
			require.NoError(t, err)
			func() {
				defer func() { require.NoError(t, b.head.Close()) }()
				for _, tables := range stages {
					require.NoError(t, b.publishStage(ctx, tables))
					if tables.Witness.Stage == tc.stage {
						break
					}
				}
			}()
			row := ownerTestRow(t, o)
			require.Equal(t, b.locator, row.Serving)
			binding := readPublicationBinding(headOptions().FS, row.Serving.Directory)
			require.NotZero(t, binding.id)
			require.Equal(t, row.Publication.WitnessDigest, binding.digest)
			require.NoError(t, route.Stop())

			opened := openTestLiveRoute(t, dir, id)
			_, startErr := opened.Start(ctx, liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
				return errors.New("ineligible publication reached capture")
			})
			pinErr := liveRoutePinRefusal(t, opened, id)
			for _, result := range []struct {
				name string
				err  error
			}{{"start", startErr}, {"pin", pinErr}} {
				t.Run(result.name, func(t *testing.T) {
					if tc.stage == StageSearch {
						require.ErrorIs(t, result.err, ErrPublicationWitness)
						return
					}
					var pending *ErrStagePending
					require.ErrorAs(t, result.err, &pending)
					require.Equal(t, ErrStagePending{Need: StageSearch, Published: tc.stage}, *pending)
				})
			}
			require.Equal(t, row, ownerTestRow(t, &opened.owner))
		})
	}

	for _, name := range []string{"unchanged", "recipe-drift", "frozen-input-drift"} {
		t.Run(name, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			stages := ownerTestStages(t, "package a", StageSearch, nil)
			startTestLiveRoute(t, route, stages)
			row := ownerTestRow(t, &route.owner)
			binding := readPublicationBinding(headOptions().FS, row.Serving.Directory)
			require.NotZero(t, binding.id)
			require.NoError(t, route.Stop())

			opened := openTestLiveRoute(t, dir, id)
			var recoveryPinErr error
			if name == "unchanged" {
				opened.verifyFrozen = func(context.Context, string, Witness) error {
					recoveryPinErr = liveRoutePinRefusal(t, opened, id)
					return nil
				}
			}
			current := stages[len(stages)-1].Witness
			switch name {
			case "recipe-drift":
				current.Recipe[0] ^= 2
			case "frozen-input-drift":
				current.FrozenInputs[0] ^= 1
			}
			fault := errors.New("worker failed before Search")
			workerStarted := false
			_, err := opened.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
				if name == "unchanged" {
					// The retained head passed disk checks but capture still owes a comparison.
					require.ErrorIs(t, liveRoutePinRefusal(t, opened, id), ErrStaleBase)
				}
				return decide(current, func(context.Context, string, string, RouteOffer) error {
					workerStarted = true
					require.ErrorIs(t, liveRoutePinRefusal(t, opened, id), ErrStaleBase, "a retained head must not serve during a rebuild")
					return fault
				})
			})
			if name == "unchanged" {
				require.ErrorIs(t, recoveryPinErr, ErrStaleBase, "Pin during frozen-input verification")
				require.False(t, workerStarted, "unchanged capture should reuse the retained publication")
				require.NoError(t, err)
				snap, release, err := opened.Pin(id)
				require.NoError(t, err, "successful capture must clear the recovery refusal")
				_, publication, err := snap.PublicationWithID()
				closeErr := snap.Close()
				release()
				require.NoError(t, errors.Join(err, closeErr))
				require.Equal(t, binding.id, publication)

				moved := id
				moved.Commit = "moved"
				require.ErrorIs(t, liveRoutePinRefusal(t, opened, moved), ErrStaleBase)
				require.NoError(t, opened.Disable())
				require.ErrorIs(t, liveRoutePinRefusal(t, opened, id), ErrStaleBase)
			} else {
				require.ErrorIs(t, err, fault)
				require.ErrorIs(t, err, ErrStaleBase)
				require.ErrorIs(t, liveRoutePinRefusal(t, opened, id), ErrStaleBase, "a failed rebuild must not expose a retained head")
			}
			require.Equal(t, row, ownerTestRow(t, &opened.owner))
			require.Equal(t, binding, readPublicationBinding(headOptions().FS, row.Serving.Directory))
		})
	}
}

func TestLiveRouteEqualVersionNeedsMatchingFrozenInputs(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	stages := ownerTestStages(t, "package a", StageSearch, nil)
	startTestLiveRoute(t, route, stages)
	old := stages[len(stages)-1].Witness
	current := old
	current.FrozenInputs[0] = 1
	require.Equal(t, old.Version(), current.Version())
	require.NoError(t, route.Disable())
	fault := errors.New("worker reached after frozen inputs changed")
	_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(current, func(context.Context, string, string, RouteOffer) error { return fault })
	})
	require.ErrorIs(t, err, fault)
	require.ErrorIs(t, err, ErrStaleBase)
}

func TestLiveRouteKeepsCheckedSwitchAfterLateWorkerFault(t *testing.T) {
	for _, stage := range []string{"ack", "exit"} {
		t.Run(stage, func(t *testing.T) {
			dir, id := liveRouteFixture(t)
			route := openTestLiveRoute(t, dir, id)
			startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
			old := ownerTestRow(t, &route.owner)
			require.NoError(t, route.Disable())
			stages := ownerTestStages(t, "package b", StageSearch, nil)
			fault := errors.New(stage + " fault")
			var selected LocalPublicationRecord
			worker := liveTestStageWorker(stages, func(s Stage) error {
				if s != StageSearch {
					return nil
				}
				row := ownerTestRow(t, &route.owner)
				require.NotEqual(t, old.Serving, row.Serving)
				selected = row.Publication
				snap, release, err := route.Pin(id)
				require.NoError(t, err, "checked route serves at the switch, even before ACK")
				defer release()
				defer snap.Close()
				if stage == "ack" {
					return fault
				}
				return nil
			}, func() error { return fault })
			diagnostic, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
				return decide(stages[0].Witness, worker)
			})
			if stage == "ack" {
				require.NoError(t, err, "failed ACK cannot undo a checked switch")
			} else {
				require.NoError(t, err, "nonzero exit cannot undo a checked switch")
			}
			require.ErrorIs(t, diagnostic, fault)
			require.NoError(t, route.Stop())
			reopened := openTestLiveRoute(t, dir, id)
			_, err = reopened.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
				return decide(stages[0].Witness, func(context.Context, string, string, RouteOffer) error { return errors.New("unexpected worker") })
			})
			require.NoError(t, err)
			snap, release, err := reopened.Pin(id)
			require.NoError(t, err)
			defer release()
			defer snap.Close()
			_, digest, err := snap.PublicationWithDigest()
			require.NoError(t, err)
			require.Equal(t, selected.WitnessDigest, digest)
		})
	}
}

func TestLiveRouteDefiniteSwitchFailureKeepsOld(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	startTestLiveRoute(t, route, ownerIsolationStages(t, "checked", []RebuildIsolationAffectedScope{}, nil))
	old := ownerTestRow(t, &route.owner)
	require.NoError(t, route.Disable())
	stages := ownerTestStages(t, "package b", StageSearch, nil)
	err := runLiveStages(t.Context(), route, liveRouteObservation(id), stages)
	require.ErrorIs(t, err, ErrCoverageRegression)
	require.Equal(t, old, ownerTestRow(t, &route.owner))
	require.Equal(t, old.Serving.Directory, route.serving.head.directory)
}
