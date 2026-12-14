package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func TestLiveRouteRevokedRetainPreservesReservedCandidate(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	stages := ownerTestStages(t, "package a", StageSearch, nil)
	var candidateDir string
	_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, func(ctx context.Context, dir, incarnation string, offer RouteOffer) error {
			candidateDir = dir
			tables := stages[0]
			tables.Incarnation = incarnation
			return offer(ctx, tables, route.Disable, func() error { t.Error("revoked offer ACKed"); return nil })
		})
	})
	require.ErrorIs(t, err, ErrStaleBase)
	require.NotEmpty(t, candidateDir)
	require.DirExists(t, candidateDir, "a revoked worker must not delete its reservation")
	require.Equal(t, candidateDir, ownerTestRow(t, &route.owner).Candidate.Directory)
}

func TestLiveRouteRevokedCatalogWriteDoesNotACK(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	stages := ownerTestStages(t, "package a", StageSearch, nil)
	set := route.owner.catalog.set
	var revoked bool
	route.owner.catalog.set = func(key, raw []byte, opts *pebble.WriteOptions) error {
		var row routeCheckout
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if row.Serving != (routeLocator{}) {
			revoked = true
			if err := route.Disable(); err != nil {
				return err
			}
		}
		return set(key, raw, opts)
	}
	var acks int
	diagnostic, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, liveTestStageWorker(stages, func(Stage) error { acks++; return nil }, nil))
	})
	require.True(t, revoked)
	require.NoError(t, err, "admitted catalog write may finish")
	require.NotZero(t, ownerTestRow(t, &route.owner).Serving)
	require.Equal(t, len(stages)-1, acks, "a revoked offer must not ACK a committed catalog write")
	require.ErrorIs(t, diagnostic, ErrStaleBase)
}

func TestLiveRouteRejectsExtraOfferAfterTerminalPublication(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		dir, id := liveRouteFixture(t)
		route := openTestLiveRoute(t, dir, id)
		stages := ownerTestStages(t, "package a", StageSearch, nil)
		fault := errors.New("uncertain write before commit")
		if uncertain {
			set := route.owner.catalog.set
			route.owner.catalog.set = func(key, raw []byte, opts *pebble.WriteOptions) error {
				var row routeCheckout
				if err := json.Unmarshal(raw, &row); err != nil {
					return err
				}
				if row.Serving != (routeLocator{}) {
					return fault
				}
				return set(key, raw, opts)
			}
		}
		var extraErr error
		var retained bool
		_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
			return decide(stages[0].Witness, func(ctx context.Context, dir, incarnation string, offer RouteOffer) error {
				firstErr := liveTestStageWorker(stages, nil, nil)(ctx, dir, incarnation, offer)
				last := stages[len(stages)-1]
				last.Incarnation = incarnation
				extraErr = offer(ctx, last, func() error {
					retained = true
					return errors.New("unexpected retain")
				}, func() error { t.Error("extra offer ACKed"); return nil })
				return firstErr
			})
		})
		if uncertain {
			require.ErrorIs(t, err, fault)
		} else {
			require.NoError(t, err)
		}
		require.False(t, retained, "extra offers must not retain storage after a terminal write")
		require.ErrorIs(t, extraErr, ErrStaleBase)
	}
}

func TestLiveRouteRefusesFailedRetainAndMovedOffer(t *testing.T) {
	for _, moved := range []bool{false, true} {
		dir, id := liveRouteFixture(t)
		route := openTestLiveRoute(t, dir, id)
		stages := ownerTestStages(t, "package a", StageSearch, nil)
		fault := errors.New("retain failed")
		offering := false
		observe := func(context.Context) (RouteCheckoutIdentity, error) {
			seen := id
			if offering && moved {
				seen.Ref = "refs/heads/moved"
			}
			return seen, nil
		}
		var retained, acked bool
		_, err := route.Start(t.Context(), observe, func(_ context.Context, decide func(Witness, RouteWorker) error) error {
			return decide(stages[0].Witness, func(ctx context.Context, _ string, incarnation string, offer RouteOffer) error {
				offering = true
				tables := stages[0]
				tables.Incarnation = incarnation
				return offer(ctx, tables, func() error { retained = true; return fault }, func() error { acked = true; return nil })
			})
		})
		require.False(t, acked, "a refused offer must not ACK")
		require.Equal(t, !moved, retained, "identity must be checked before retain")
		if moved {
			require.ErrorIs(t, err, ErrStaleBase)
		} else {
			require.ErrorIs(t, err, fault)
		}
		require.Zero(t, ownerTestRow(t, &route.owner).Serving)
	}
}
