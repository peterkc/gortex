package main

import (
	"context"
	"crypto/sha256"
	"errors"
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

type daemonRebuildRoutes struct {
	// configMutation serializes the configure/pending membership check.
	// Neither indexing nor applying a published reload holds this lock.
	configMutation         sync.Mutex
	pendingTracks          map[*pendingRebuildTrack]bool
	pairings               map[rebuildPair]error // configMutation, except during construction
	afterTrackCheckForTest func()
	mu                     sync.RWMutex
	selected               map[string]*daemonRebuildRoute
	retained               map[string]*daemonRebuildRoute // Disabled owners can still have readers.
	workers                sync.WaitGroup
	stopping               bool

	afterWorkspaceSnapshotForTest func()
}

// Tests replace these to reach host failures that a real checkout cannot produce.
var (
	daemonRebuildExecutable = os.Executable
	stopDaemonRebuildRoute  = (*store_pebble.LiveRoute).Stop
)

type daemonRebuildRoute struct {
	// The selection lock protects start/cancel. open serializes opening the
	// same store across activations; mu publishes the result to search.
	cancel      context.CancelFunc
	open        sync.Mutex
	mu          sync.Mutex
	route       *store_pebble.LiveRoute
	exe, leases string
	openErr     error
	pairingErr  error
}

func newDaemonRebuildRoutes(gc *config.GlobalConfig) *daemonRebuildRoutes {
	if gc == nil {
		return nil
	}
	var routes *daemonRebuildRoutes
	for _, entry := range gc.ReposSnapshot() {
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

// rebuildPairingRefusals checks configured roots without inspecting graph edges.
type rebuildPair struct{ root, peer, kind string }

func observeRebuildWorkspace(repo config.RepoEntry) config.WorkspaceObservation {
	path := filepath.Join(repo.Path, ".gortex.yaml")
	cfg, err := config.ParseWorkspaceFile(path)
	if os.IsNotExist(err) {
		err = nil
	} else if err != nil {
		err = fmt.Errorf("%s: %w", path, err)
	}
	return config.WorkspaceObservation{Config: cfg, Err: err}
}

func rebuildPairingRefusals(gc *config.GlobalConfig, workspaceConfig func(config.RepoEntry) config.WorkspaceObservation) map[rebuildPair]error {
	entries := gc.ReposSnapshot()
	var selected bool
	for _, entry := range entries {
		selected = selected || entry.RebuildFull
	}
	if !selected {
		return nil
	}
	type member struct {
		root, workspace string
		deps            []config.CrossWorkspaceDep
		err             error
		selected        bool
	}
	members := make([]member, 0, len(entries))
	for _, entry := range entries {
		observed := workspaceConfig(entry)
		m := member{root: pathkey.CanonicalExistingRoot(entry.Path), workspace: indexer.EffectiveWorkspaceID(entry, observed.Config), selected: entry.RebuildFull, err: observed.Err}
		if observed.Config != nil {
			m.deps = observed.Config.CrossWorkspaceDeps
		}
		members = append(members, m)
	}
	dependsOn := func(m member, workspace string) bool {
		for _, dep := range m.deps {
			if dep.Workspace == workspace {
				return true
			}
		}
		return false
	}
	refused := make(map[rebuildPair]error)
	for _, a := range members {
		if !a.selected {
			continue
		}
		for _, b := range members {
			if b.root == a.root {
				continue
			}
			for _, m := range []member{a, b} {
				if m.err != nil {
					refused[rebuildPair{a.root, m.root, "workspace file error"}] = &config.RebuildPairingError{Message: fmt.Sprintf("rebuild Full pairing cannot be excluded: %v", m.err)}
				}
			}
			var kind string
			switch {
			case a.workspace == b.workspace:
				kind = "shared workspace"
			case dependsOn(a, b.workspace), dependsOn(b, a.workspace):
				kind = "cross_workspace_deps"
			default:
				continue
			}
			refused[rebuildPair{a.root, b.root, kind}] = &config.RebuildPairingError{Message: fmt.Sprintf("rebuild Full pairing with %q through %s: %s", b.root, kind, errors.ErrUnsupported)}
		}
	}
	return refused
}

type pendingRebuildTrack struct {
	entry     config.RepoEntry
	workspace config.WorkspaceObservation
}

// pairingWithPending includes admitted tracks only for checking, not for
// publication. The caller holds configMutation.
func (r *daemonRebuildRoutes) pairingWithPending(entries []config.RepoEntry, workspace func(config.RepoEntry) config.WorkspaceObservation, extra *pendingRebuildTrack) map[rebuildPair]error {
	byRoot := make(map[string]*pendingRebuildTrack, len(r.pendingTracks)+1)
	for pending := range r.pendingTracks {
		byRoot[pending.entry.Path] = pending
	}
	if extra != nil {
		byRoot[extra.entry.Path] = extra
	}
	for _, entry := range entries {
		delete(byRoot, pathkey.CanonicalExistingRoot(entry.Path))
	}
	for _, pending := range byRoot {
		entries = append(entries, pending.entry)
	}
	return rebuildPairingRefusals(&config.GlobalConfig{Repos: entries}, func(entry config.RepoEntry) config.WorkspaceObservation {
		if pending := byRoot[entry.Path]; pending != nil {
			return pending.workspace
		}
		return workspace(entry)
	})
}

func (r *daemonRebuildRoutes) admitTrack(cm *config.ConfigManager, entry config.RepoEntry) (func(), error) {
	entry.Path = pathkey.CanonicalExistingRoot(entry.Path)
	pending := &pendingRebuildTrack{entry: entry, workspace: observeRebuildWorkspace(entry)}
	entries, observed := r.lockWorkspaceSnapshot(cm)
	defer r.configMutation.Unlock()
	for _, existing := range entries {
		if pathkey.EqualPaths(pathkey.CanonicalExistingRoot(existing.Path), entry.Path) {
			return func() {}, nil // already configured; no new pair
		}
	}
	for pair, err := range r.pairingWithPending(entries, func(repo config.RepoEntry) config.WorkspaceObservation {
		return observed[repo.Path]
	}, pending) {
		if r.pairings[pair] != nil {
			continue
		}
		return nil, fmt.Errorf("disable rebuild_full for %q before tracking %q: %w", pair.root, entry.Path, err)
	}
	if r.afterTrackCheckForTest != nil {
		r.afterTrackCheckForTest()
	}
	if r.pendingTracks == nil {
		r.pendingTracks = make(map[*pendingRebuildTrack]bool)
	}
	r.pendingTracks[pending] = true
	return func() {
		r.configMutation.Lock()
		delete(r.pendingTracks, pending)
		r.configMutation.Unlock()
	}, nil
}

// lockWorkspaceSnapshot reads workspace files outside configMutation and returns
// with the lock held. AddRepo updates the roster without a manager revision.
func (r *daemonRebuildRoutes) lockWorkspaceSnapshot(cm *config.ConfigManager) ([]config.RepoEntry, map[string]config.WorkspaceObservation) {
	for {
		gc, revision := cm.Global(), cm.Revision()
		observed := rebuildWorkspaceSnapshot(cm, gc.ReposSnapshot())
		if r.afterWorkspaceSnapshotForTest != nil {
			r.afterWorkspaceSnapshotForTest()
		}
		r.configMutation.Lock()
		if cm.Global() == gc && cm.Revision() == revision {
			entries := gc.ReposSnapshot()
			var selected, missing bool
			for _, repo := range entries {
				_, ok := observed[repo.Path]
				missing = missing || !ok
				selected = selected || repo.RebuildFull
			}
			if !selected || !missing {
				return entries, observed
			}
		}
		r.configMutation.Unlock()
	}
}

func rebuildWorkspaceSnapshot(cm *config.ConfigManager, entries []config.RepoEntry) map[string]config.WorkspaceObservation {
	observed := make(map[string]config.WorkspaceObservation)
	for _, entry := range entries {
		if !entry.RebuildFull {
			continue
		}
		for _, repo := range entries {
			// Check current read errors, but use the published policy for an
			// already loaded repo. Only reload/reindex changes that policy.
			value := observeRebuildWorkspace(repo)
			if cfg := cm.LastGoodWorkspace(config.ResolvePrefix(repo), repo.Path); cfg != nil {
				value.Config = cfg
			}
			observed[repo.Path] = value
		}
		break
	}
	return observed
}

func (r *daemonRebuildRoutes) checkReindexWorkspace(cm *config.ConfigManager, root string, value config.WorkspaceObservation, logger *zap.Logger) func() {
	entries, observed := r.lockWorkspaceSnapshot(cm)
	r.pairings = r.pairingWithPending(entries, func(repo config.RepoEntry) config.WorkspaceObservation {
		if pathkey.EqualPaths(pathkey.CanonicalExistingRoot(repo.Path), root) {
			return value
		}
		return observed[repo.Path]
	}, nil)
	r.setPairingRefusals(r.pairings, logger)
	return r.configMutation.Unlock
}

func (r *daemonRebuildRoutes) setPairingRefusals(pairs map[rebuildPair]error, logger *zap.Logger) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setPairingRefusalsLocked(pairs, logger)
}

func (r *daemonRebuildRoutes) setPairingRefusalsLocked(pairs map[rebuildPair]error, logger *zap.Logger) {
	for root, entry := range r.selected {
		var refusal error
		for pair, err := range pairs {
			if pair.root == root && (refusal == nil || pair.kind == "workspace file error") {
				refusal = err
			}
		}
		if refusal != nil && (entry.pairingErr == nil || refusal.Error() != entry.pairingErr.Error()) {
			logger.Warn("daemon: checked rebuild route refused", zap.String("root", root), zap.Error(refusal))
		}
		entry.pairingErr = refusal
	}
}

// applySelection is serialized by the controller. Revoke before the next
// reload can re-enable a retained owner. Search never waits for Disable I/O.
func (r *daemonRebuildRoutes) applySelection(gc *config.GlobalConfig, logger *zap.Logger) {
	next := newDaemonRebuildRoutes(gc)
	r.configMutation.Lock()
	r.mu.Lock()
	if r.stopping {
		r.mu.Unlock()
		r.configMutation.Unlock()
		return
	}
	if r.retained == nil {
		r.retained = make(map[string]*daemonRebuildRoute)
	}
	var revoke []*store_pebble.LiveRoute
	for root, entry := range r.selected {
		if next != nil && next.selected[root] != nil {
			continue
		}
		if entry.cancel != nil {
			entry.cancel()
			entry.cancel = nil
		}
		entry.mu.Lock()
		if entry.route != nil {
			revoke = append(revoke, entry.route)
		}
		entry.openErr = nil
		entry.mu.Unlock()
		delete(r.selected, root)
		r.retained[root] = entry
	}
	if next != nil {
		for root, entry := range next.selected {
			if r.selected[root] != nil {
				continue
			}
			if retained := r.retained[root]; retained != nil {
				entry = retained
				delete(r.retained, root)
			}
			r.selected[root] = entry
		}
	}
	r.setPairingRefusalsLocked(r.pairings, logger)
	r.mu.Unlock()
	r.configMutation.Unlock()
	for _, route := range revoke {
		if err := route.Disable(); err != nil {
			logger.Warn("daemon: disable checked rebuild route", zap.Error(err))
		}
	}
}

func (r *daemonRebuildRoutes) start(ctx context.Context, root string, cfg config.IndexConfig, logger *zap.Logger) {
	root = pathkey.CanonicalExistingRoot(root)
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.selected[root]
	if r.stopping || entry == nil || ctx.Err() != nil || entry.cancel != nil || entry.pairingErr != nil {
		return
	}
	ctx, entry.cancel = context.WithCancel(ctx)
	r.workers.Go(func() {
		route, exe, leases, err := entry.openRoute(ctx, root)
		if err == nil {
			err = indexer.StartRebuildRoute(ctx, route, root, cfg, logger, exe, []string{rebuildBuildWorkerCommand}, leases)
		}
		if err != nil {
			logger.Warn("daemon: checked rebuild route failed", zap.String("root", root), zap.Error(err))
			return
		}
		logger.Info("daemon: checked rebuild route ready", zap.String("root", root))
	})
}

func (e *daemonRebuildRoute) openRoute(ctx context.Context, root string) (*store_pebble.LiveRoute, string, string, error) {
	e.open.Lock()
	defer e.open.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, "", "", err
	}
	e.mu.Lock()
	route, exe, leases := e.route, e.exe, e.leases
	e.mu.Unlock()
	if route != nil {
		return route, exe, leases, nil
	}
	route, exe, leases, err := openDaemonRebuildRoute(ctx, root)
	e.mu.Lock()
	e.route, e.exe, e.leases = route, exe, leases
	if ctx.Err() == nil {
		e.openErr = err
	}
	e.mu.Unlock()
	return route, exe, leases, err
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
	dir := filepath.Join(state, "rebuild", fmt.Sprintf("%x", sha256.Sum256([]byte(root))))
	if rel, err := filepath.Rel(root, dir); err != nil || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", "", fmt.Errorf("rebuild route state must be outside the selected checkout")
	}
	leases := filepath.Join(dir, "leases")
	if err := os.MkdirAll(leases, 0o700); err != nil {
		return nil, "", "", err
	}
	route, err := store_pebble.OpenLiveRoute(dir, observed, indexer.VerifyRebuildFrozenInputs)
	return route, exe, leases, err
}

func (r *daemonRebuildRoutes) hasSelection() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.selected) != 0
}

func (r *daemonRebuildRoutes) isSelected(root string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.selected[root] != nil
}

func (r *daemonRebuildRoutes) pin(ctx context.Context, root string) (gortexmcp.RebuildSnapshotPin, error) {
	r.mu.RLock()
	entry := r.selected[root]
	if entry == nil {
		r.mu.RUnlock()
		return gortexmcp.RebuildSnapshotPin{}, nil
	}
	pairingErr := entry.pairingErr
	r.mu.RUnlock()
	pin := (gortexmcp.RebuildSnapshotPin{CheckoutRoot: root}).WithPilotAdmission()
	if pairingErr != nil {
		return pin, pairingErr
	}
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
	r.mu.Lock()
	r.stopping = true
	for _, entry := range r.selected {
		if entry.cancel != nil {
			entry.cancel()
		}
	}
	r.mu.Unlock()
	r.workers.Wait()
	for _, routes := range []map[string]*daemonRebuildRoute{r.selected, r.retained} {
		for root, entry := range routes {
			if entry.route != nil {
				if err := stopDaemonRebuildRoute(entry.route); err != nil {
					logger.Warn("daemon: close rebuild route", zap.String("root", root), zap.Error(err))
				}
			}
		}
	}
}
