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

	"github.com/stretchr/testify/require"
)

func runLiveStages(ctx context.Context, route *LiveRoute, observe func(context.Context) (RouteCheckoutIdentity, error), stages []StageTables,
	ack func(Stage) error, wait func() error,
) error {
	return route.Start(ctx, observe, func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, func(ctx context.Context, _ string, incarnation string, offer RouteOffer) error {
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
		})
	})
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
				build <- route.Start(t.Context(), liveRouteObservation(id), func(ctx context.Context, decide func(Witness, RouteWorker) error) error {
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
	route.writer.Lock()
	go func() {
		close(queued)
		result <- route.Start(ctx, func(context.Context) (RouteCheckoutIdentity, error) { observed++; return id, nil }, nil)
	}()
	<-queued
	cancel()
	require.NoError(t, route.Disable())
	route.writer.Unlock()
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
	go func() { result <- runLiveStages(t.Context(), route, observe, stages, nil, nil) }()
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
			err := opened.Start(t.Context(), liveRouteObservation(id), func(context.Context, func(Witness, RouteWorker) error) error {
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
		w, publication, readErr := snap.PublicationWithID()
		readDone()
		require.NoError(t, <-stopped)
		require.False(t, closedEarly, "catalog closed before reader drain")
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
	err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		require.ErrorIs(t, decide(Witness{Profile: DefaultProfile}, nil), ErrStaleBase)
		return nil
	})
	require.ErrorIs(t, err, ErrStaleBase)
	_, _, err = route.Pin(id)
	require.ErrorIs(t, err, ErrStaleBase)
}

func TestLiveRoutePinRefusesMissingHandle(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	route.active = &routeActivation{cancel: func() {}}
	_, _, err := route.Pin(id)
	require.ErrorIs(t, err, ErrNotPublished)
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
	err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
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
			err := runLiveStages(t.Context(), route, liveRouteObservation(id), stages, func(s Stage) error {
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
			if stage == "ack" {
				require.NoError(t, err, "failed ACK cannot undo a checked switch")
			} else {
				require.NoError(t, err, "nonzero exit cannot undo a checked switch")
			}
			require.ErrorIs(t, route.WorkerError(), fault)
			require.NoError(t, route.Stop())
			reopened := openTestLiveRoute(t, dir, id)
			err = reopened.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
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
	err := runLiveStages(t.Context(), route, liveRouteObservation(id), stages, nil, nil)
	require.ErrorIs(t, err, ErrCoverageRegression)
	require.Equal(t, old, ownerTestRow(t, &route.owner))
	require.Equal(t, old.Serving.Directory, route.serving.head.directory)
	require.NoError(t, route.WorkerError())
}
