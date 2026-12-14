package store_pebble

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"
)

func TestLiveRouteCloseRechecksHeadOwnership(t *testing.T) {
	for _, tc := range []string{"still held", "replacement", "final release"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			h, err := OpenHead(dir, testHeadIncarnation, FullProfile)
			require.NoError(t, err)
			old := &liveRouteHead{head: h}
			current := old
			if tc == "still held" || tc == "final release" {
				old.refs = 1
			} else {
				current = &liveRouteHead{refs: 1}
			}
			route := &LiveRoute{heads: map[string]*liveRouteHead{dir: current}}
			if tc == "final release" {
				route.dropLocked(old)
			} else {
				// State at recheck, after another holder reused or replaced
				// the slot while this closer waited for writer.
				route.closeUnheld(old)
			}
			got := route.heads[dir]
			if got != nil {
				require.NoError(t, h.Close())
			}
			if tc == "final release" {
				require.Nil(t, got, "the final drop must close the current slot")
			} else {
				require.Same(t, current, got, "a stale closer cannot remove a held or replaced slot")
			}
		})
	}
}

func TestLiveRouteNilSlotHasNoReferenceToRelease(t *testing.T) {
	route := &LiveRoute{}
	require.False(t, route.lastRef(nil), "a cold route has no old handle to close")
}

type routeMatrixCloseFaultFS struct {
	vfs.FS
	fault error
}

type routeMatrixCloseFaultLock struct {
	io.Closer
	fault error
}

func (fs routeMatrixCloseFaultFS) Lock(name string) (io.Closer, error) {
	lock, err := fs.FS.Lock(name)
	if err != nil {
		return nil, err
	}
	return routeMatrixCloseFaultLock{Closer: lock, fault: fs.fault}, nil
}

func (l routeMatrixCloseFaultLock) Close() error { return errors.Join(l.Closer.Close(), l.fault) }

func TestLiveRouteDisableReportsHeadCloseFailure(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route, err := OpenLiveRoute(dir, id, func(context.Context, string, Witness) error { return nil })
	require.NoError(t, err)
	fault := errors.New("head lock close failed")
	path := filepath.Join(t.TempDir(), "faulty-head")
	opts := headOptions()
	opts.FS = routeMatrixCloseFaultFS{FS: opts.FS, fault: fault}
	db, err := pebble.Open(path, opts)
	require.NoError(t, err)
	h := &liveRouteHead{head: &Head{directory: path, db: db}, refs: 1}
	route.heads[path], route.serving = h, h
	disableErr := route.Disable()
	stopErr := route.Stop()
	require.ErrorIs(t, disableErr, fault, "head close failure must be visible to the caller")
	require.ErrorIs(t, stopErr, fault, "the later Stop must retain the close failure")
}

func TestLiveRouteReservationRetainsItsPriorUntilWorkerExit(t *testing.T) {
	dir, id := liveRouteFixture(t)
	route := openTestLiveRoute(t, dir, id)
	startTestLiveRoute(t, route, ownerTestStages(t, "package a", StageSearch, nil))
	prior := route.serving
	require.NoError(t, route.Disable())
	stages := ownerTestStages(t, "package b", StageSearch, nil)
	fault := errors.New("worker exits without publishing")
	var refs int
	_, err := route.Start(t.Context(), liveRouteObservation(id), func(_ context.Context, decide func(Witness, RouteWorker) error) error {
		return decide(stages[0].Witness, func(context.Context, string, string, RouteOffer) error {
			// After recovery the owner and worker each hold this checked head.
			route.mu.Lock()
			refs = route.serving.refs
			if refs == 1 {
				route.serving.refs++ // keep teardown valid even on a missing worker ref
			}
			route.mu.Unlock()
			return fault
		})
	})
	require.ErrorIs(t, err, fault)
	require.Equal(t, 2, refs, "the candidate must retain the old checked head through worker exit")
	require.Equal(t, 1, route.serving.refs)
	require.Equal(t, prior.head.directory, route.serving.head.directory)
}
