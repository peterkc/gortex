package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/platform"
	"go.uber.org/zap"
)

// Warmup launches the selected routes and is joined before stop. The map is
// immutable from server construction, so a registered checkout cannot fall
// through to Native while its route is opening or its open has failed.
type daemonRebuildRoutes struct {
	selected map[string]*daemonRebuildRoute
	workers  sync.WaitGroup
}

// Tests replace these to reach host failures that a real checkout cannot produce.
var (
	daemonRebuildExecutable = os.Executable
	stopDaemonRebuildRoute  = (*store_pebble.LiveRoute).Stop
)

type daemonRebuildRoute struct {
	start   sync.Once
	mu      sync.Mutex
	route   *store_pebble.LiveRoute
	openErr error
}

func newDaemonRebuildRoutes(gc *config.GlobalConfig) *daemonRebuildRoutes {
	if gc == nil {
		return nil
	}
	var routes *daemonRebuildRoutes
	for _, entry := range gc.Repos {
		if !entry.RebuildFull {
			continue
		}
		if routes == nil {
			routes = &daemonRebuildRoutes{selected: make(map[string]*daemonRebuildRoute)}
		}
		routes.selected[pathkey.CanonicalExistingRoot(entry.Path)] = &daemonRebuildRoute{}
	}
	return routes
}

func (r *daemonRebuildRoutes) start(ctx context.Context, root string, cfg config.IndexConfig, logger *zap.Logger) {
	root = pathkey.CanonicalExistingRoot(root)
	entry := r.selected[root]
	if entry == nil || ctx.Err() != nil {
		return
	}
	entry.start.Do(func() {
		r.workers.Go(func() {
			route, exe, leases, err := openDaemonRebuildRoute(ctx, root)
			entry.mu.Lock()
			entry.route, entry.openErr = route, err
			entry.mu.Unlock()
			if err == nil {
				err = indexer.StartRebuildRoute(ctx, route, root, cfg, logger, exe, []string{rebuildBuildWorkerCommand}, leases)
			}
			if err != nil {
				logger.Warn("daemon: checked rebuild route failed", zap.String("root", root), zap.Error(err))
				return
			}
			logger.Info("daemon: checked rebuild route ready", zap.String("root", root))
		})
	})
}

func (s *daemonState) startRegisteredRebuildRoute(ctx context.Context, root, prefix string, loadErr error, logger *zap.Logger) {
	if err := ctx.Err(); err != nil {
		logger.Info("daemon: checked rebuild route start cancelled", zap.String("root", root), zap.Error(err))
		return
	}
	meta := s.multiIndexer.GetMetadata(prefix)
	err := loadErr
	switch {
	case err != nil:
	case meta == nil:
		err = fmt.Errorf("repository metadata missing for %q", prefix)
	case !pathkey.EqualPaths(root, meta.RootPath):
		err = fmt.Errorf("registered root %q does not match", meta.RootPath)
	default:
		s.rebuild.start(ctx, meta.RootPath, s.configManager.GetRepoConfig(prefix).Index, logger)
		return
	}
	logger.Warn("daemon: skipped checked rebuild route start", zap.String("root", root), zap.Error(err))
}

func openDaemonRebuildRoute(ctx context.Context, root string) (*store_pebble.LiveRoute, string, string, error) {
	observed, err := indexer.ObserveRebuildCheckout(ctx, root)
	if err != nil {
		return nil, "", "", err
	}
	exe, err := daemonRebuildExecutable()
	if err != nil {
		return nil, "", "", err
	}
	state := pathkey.CanonicalPath(platform.DataDir())
	if rel, err := filepath.Rel(root, state); err != nil || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", "", fmt.Errorf("rebuild route state must be outside the selected checkout")
	}
	dir := filepath.Join(state, "rebuild", fmt.Sprintf("%x", sha256.Sum256([]byte(root))))
	leases := filepath.Join(dir, "leases")
	if err := os.MkdirAll(leases, 0o700); err != nil {
		return nil, "", "", err
	}
	route, err := store_pebble.OpenLiveRoute(dir, observed, indexer.VerifyRebuildFrozenInputs)
	return route, exe, leases, err
}

func (r *daemonRebuildRoutes) isSelected(root string) bool { return r.selected[root] != nil }

func (r *daemonRebuildRoutes) pin(ctx context.Context, root string) (gortexmcp.RebuildSnapshotPin, error) {
	entry := r.selected[root]
	if entry == nil {
		return gortexmcp.RebuildSnapshotPin{}, nil
	}
	pin := (gortexmcp.RebuildSnapshotPin{CheckoutRoot: root}).WithPilotAdmission()
	entry.mu.Lock()
	route, err := entry.route, entry.openErr
	entry.mu.Unlock()
	if err != nil {
		return pin, err
	}
	if route == nil {
		return pin, store_pebble.ErrStaleBase
	}
	observed, err := indexer.ObserveRebuildCheckout(ctx, root)
	if err != nil {
		return pin, err
	}
	pin.Snapshot, pin.Release, err = route.Pin(observed)
	return pin, err
}

func (r *daemonRebuildRoutes) stop(logger *zap.Logger) {
	if r == nil {
		return
	}
	r.workers.Wait()
	for root, entry := range r.selected {
		if entry.route != nil {
			if err := stopDaemonRebuildRoute(entry.route); err != nil {
				logger.Warn("daemon: close rebuild route", zap.String("root", root), zap.Error(err))
			}
		}
	}
}
