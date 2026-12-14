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
	// configMutation serializes pairing checks, workspace/global config
	// publication, pending Track membership, and applying route selection.
	configMutation         sync.Mutex
	pendingTracks          map[*pendingRebuildTrack]bool
	pairings               map[rebuildPair]error // configMutation, except during construction
	afterTrackCheckForTest func()
	mu                     sync.RWMutex
	selected               map[string]*daemonRebuildRoute
	selectionGeneration    uint64
	retained               map[string]*daemonRebuildRoute // Disabled owners can still have readers.
	workers                sync.WaitGroup
	stopping               bool
	lifetime               context.Context // Set before the daemon exposes routes.

	snapshotMu       sync.Mutex
	snapshotConfig   *config.GlobalConfig
	snapshotRevision uint64
	snapshotRepos    []rebuildPairingRepo
	snapshotFallback map[string]config.WorkspaceObservation
	snapshotRoots    map[string]string

	afterWorkspaceSnapshotForTest func()
	readPairingWorkspaceForTest   func(config.RepoEntry) config.WorkspaceObservation
	canonicalSnapshotReposForTest func([]config.RepoEntry) []rebuildPairingRepo
}

// Tests replace these to reach host failures that a real checkout cannot produce.
var (
	daemonRebuildExecutable = os.Executable
	stopDaemonRebuildRoute  = (*store_pebble.LiveRoute).Stop
)

type daemonRebuildRoute struct {
	repo config.RepoEntry // last applied configuration, guarded by the selection lock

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
		routes.selected[pathkey.CanonicalExistingRoot(entry.Path)] = &daemonRebuildRoute{repo: entry}
	}
	return routes
}

type rebuildPair struct{ root, peer, kind string }

const rebuildWorkspaceFileError = "workspace file error"

type rebuildPairingRepo struct {
	config.RepoEntry
	root string
}

func rebuildPairingRepos(gc *config.GlobalConfig) []rebuildPairingRepo {
	return canonicalPairingRepos(gc.ReposSnapshot())
}

func hasRebuildOptIn(entries []config.RepoEntry) bool {
	for _, entry := range entries {
		if entry.RebuildFull {
			return true
		}
	}
	return false
}

func canonicalPairingRepos(entries []config.RepoEntry) []rebuildPairingRepo {
	repos := make([]rebuildPairingRepo, 0, len(entries))
	for _, entry := range entries {
		repos = append(repos, rebuildPairingRepo{entry, pathkey.CanonicalExistingRoot(entry.Path)})
	}
	return repos
}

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

// rebuildPairingRefusals uses a canonical snapshot and does not inspect the filesystem.
func rebuildPairingRefusals(entries []rebuildPairingRepo, workspaceConfig func(rebuildPairingRepo) config.WorkspaceObservation) map[rebuildPair]error {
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
		m := member{root: entry.root, workspace: indexer.EffectiveWorkspaceID(entry.RepoEntry, observed.Config), selected: entry.RebuildFull, err: observed.Err}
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
			if readErr := errors.Join(a.err, b.err); readErr != nil {
				refused[rebuildPair{a.root, b.root, rebuildWorkspaceFileError}] = &config.RebuildPairingError{Message: fmt.Sprintf("rebuild Full pairing cannot be excluded: %v", readErr)}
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
	entry     rebuildPairingRepo
	workspace config.WorkspaceObservation
}

// pairingWithPending includes admitted tracks only for checking, not for
// publication. The caller holds configMutation.
func (r *daemonRebuildRoutes) pairingWithPending(entries []rebuildPairingRepo, workspace func(rebuildPairingRepo) config.WorkspaceObservation, extra *pendingRebuildTrack) map[rebuildPair]error {
	byRoot := make(map[string]*pendingRebuildTrack, len(r.pendingTracks)+1)
	for pending := range r.pendingTracks {
		byRoot[pending.entry.root] = pending
	}
	if extra != nil {
		byRoot[extra.entry.root] = extra
	}
	entries = append([]rebuildPairingRepo(nil), entries...)
	r.mu.RLock()
	seen := make(map[string]bool, len(entries))
	for i := range entries {
		entry := &entries[i]
		entry.RebuildFull = entry.RebuildFull || r.selected[entry.root] != nil
		seen[entry.root] = true
		delete(byRoot, entry.root)
	}
	for root, route := range r.selected {
		if !seen[root] && route.repo.Path != "" {
			entries = append(entries, rebuildPairingRepo{route.repo, root})
			delete(byRoot, root)
		}
	}
	r.mu.RUnlock()
	for _, pending := range byRoot {
		entries = append(entries, pending.entry)
	}
	return rebuildPairingRefusals(entries, func(entry rebuildPairingRepo) config.WorkspaceObservation {
		if pending := byRoot[entry.root]; pending != nil {
			return pending.workspace
		}
		return workspace(entry)
	})
}

func (r *daemonRebuildRoutes) admitTrack(cm *config.ConfigManager, entry config.RepoEntry) (func(), error) {
	root := pathkey.CanonicalExistingRoot(entry.Path)
	pending := &pendingRebuildTrack{entry: rebuildPairingRepo{entry, root}, workspace: observeRebuildWorkspace(entry)}
	entries, observed, _ := r.lockWorkspaceSnapshot(cm, "", true)
	defer r.configMutation.Unlock()
	for _, existing := range entries {
		if pathkey.EqualPaths(existing.root, root) {
			return func() {}, nil // already configured; no new pair
		}
	}
	pairs := r.pairingWithPending(entries, func(repo rebuildPairingRepo) config.WorkspaceObservation {
		value, read := observed[repo.Path]
		if published, ok := cm.LookupPublishedWorkspaceForRoot(repo.root); ok {
			if !read {
				return published
			}
			if value.Err == nil {
				value.Err = published.Err
			}
		}
		return value
	}, pending)
	pair, err := firstRebuildPair(pairs, func(pair rebuildPair) bool { return pair.root == root || pair.peer == root })
	if err != nil {
		return nil, fmt.Errorf("disable rebuild_full for %q before tracking %q: %w", pair.root, root, err)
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
// with the lock held. The manager epoch covers both workspace and roster changes.
func (r *daemonRebuildRoutes) lockWorkspaceSnapshot(cm *config.ConfigManager, path string, track bool) ([]rebuildPairingRepo, map[string]config.WorkspaceObservation, string) {
	var pendingRoot string
	for {
		gc, revision := cm.Global(), cm.Revision()
		entries, observed := r.workspaceSnapshot(cm, gc, track)
		root := pendingRoot
		if path != "" && (len(entries) != 0 || r.hasSelection()) {
			root = r.snapshotRoot(path)
		}
		if r.afterWorkspaceSnapshotForTest != nil {
			r.afterWorkspaceSnapshotForTest()
		}
		r.configMutation.Lock()
		if cm.Global() == gc && cm.Revision() == revision {
			if root == "" && path != "" && len(r.pendingTracks) != 0 && !r.hasSelection() {
				// Even with no opt-ins, a pending Track can be checked by the
				// next reload. Resolve its published spelling without the lock.
				r.configMutation.Unlock()
				pendingRoot = pathkey.CanonicalExistingRoot(path)
				continue
			}
			return entries, observed, root
		}
		r.configMutation.Unlock()
	}
}

func (r *daemonRebuildRoutes) canonicalSnapshot(cm *config.ConfigManager, gc *config.GlobalConfig, revision uint64) []rebuildPairingRepo {
	r.snapshotMu.Lock()
	if r.snapshotConfig == gc && r.snapshotRevision == revision {
		repos := r.snapshotRepos
		r.snapshotMu.Unlock()
		return repos
	}
	r.snapshotMu.Unlock()

	entries := gc.ReposSnapshot()
	if !r.hasSelection() && !hasRebuildOptIn(entries) {
		return nil
	}
	canonicalize := canonicalPairingRepos
	if r.canonicalSnapshotReposForTest != nil {
		canonicalize = r.canonicalSnapshotReposForTest
	}
	repos := canonicalize(entries)
	roots := make(map[string]string, len(entries))
	for _, repo := range repos {
		roots[repo.Path] = repo.root
		roots[repo.root] = repo.root
	}

	r.snapshotMu.Lock()
	defer r.snapshotMu.Unlock()
	if r.snapshotConfig == gc && r.snapshotRevision == revision {
		return r.snapshotRepos
	}
	if cm.Global() == gc && gc.RepoRevision() == revision {
		r.snapshotConfig, r.snapshotRevision = gc, revision
		r.snapshotRepos, r.snapshotRoots = repos, roots
		r.snapshotFallback = make(map[string]config.WorkspaceObservation)
	}
	return repos
}

func (r *daemonRebuildRoutes) workspaceSnapshot(cm *config.ConfigManager, gc *config.GlobalConfig, track bool) ([]rebuildPairingRepo, map[string]config.WorkspaceObservation) {
	revision := gc.RepoRevision()
	repos := r.canonicalSnapshot(cm, gc, revision)
	observed := make(map[string]config.WorkspaceObservation, len(repos))
	for _, repo := range repos {
		published, bound := cm.LookupPublishedWorkspaceForRoot(repo.root)
		if bound && !track {
			continue
		}
		// A publication check uses published policy, or one bootstrap
		// observation for roots that have not published yet. Track separately
		// checks current read errors and does not use the bootstrap cache.
		r.snapshotMu.Lock()
		value, cached := r.snapshotFallback[repo.Path]
		cached = cached && r.snapshotConfig == gc && r.snapshotRevision == revision
		r.snapshotMu.Unlock()
		if track || !cached {
			read := observeRebuildWorkspace
			if r.readPairingWorkspaceForTest != nil {
				read = r.readPairingWorkspaceForTest
			}
			value = read(repo.RepoEntry)
			if !track {
				r.snapshotMu.Lock()
				if r.snapshotConfig == gc && r.snapshotRevision == revision && cm.Global() == gc && gc.RepoRevision() == revision {
					if prior, exists := r.snapshotFallback[repo.Path]; exists {
						value = prior
					} else {
						r.snapshotFallback[repo.Path] = value
					}
				}
				r.snapshotMu.Unlock()
			}
		}
		if track && published.Config != nil {
			value.Config = published.Config
		}
		observed[repo.Path] = value
	}
	return repos, observed
}

func (r *daemonRebuildRoutes) snapshotRoot(path string) string {
	r.snapshotMu.Lock()
	root, ok := r.snapshotRoots[path]
	// Roster roots are cached; aliases not in the roster are callers' inputs.
	r.snapshotMu.Unlock()
	if !ok {
		root = pathkey.CanonicalExistingRoot(path)
	}
	return root
}

func (r *daemonRebuildRoutes) checkWorkspacePairing(cm *config.ConfigManager, entry config.RepoEntry, observation func() config.WorkspaceObservation, logger *zap.Logger, start func(string)) func() {
	entries, observed, root := r.lockWorkspaceSnapshot(cm, entry.Path, false)
	if len(entries) == 0 && !r.hasSelection() && len(r.pendingTracks) == 0 {
		return r.configMutation.Unlock
	}
	value := observation()
	// A Track can publish at its final prefix before joining the roster.
	// Refresh its pending observation so another check cannot undo the refusal.
	for pending := range r.pendingTracks {
		if pathkey.EqualPaths(pending.entry.root, root) {
			pending.workspace = value
		}
	}
	if len(entries) == 0 && !r.hasSelection() {
		return r.configMutation.Unlock
	}
	checked := make(map[string]bool)
	for _, entry := range entries {
		if entry.RebuildFull {
			checked[entry.root] = true
		}
	}
	r.pairings = r.pairingWithPending(entries, func(repo rebuildPairingRepo) config.WorkspaceObservation {
		if pathkey.EqualPaths(repo.root, root) {
			return value
		}
		if published, ok := cm.LookupPublishedWorkspaceForRoot(repo.root); ok {
			return published
		}
		return observed[repo.Path]
	}, &pendingRebuildTrack{entry: rebuildPairingRepo{entry, root}, workspace: value})
	r.mu.Lock()
	cleared := r.setPairingRefusalsLocked(r.pairings, checked, logger)
	r.mu.Unlock()
	return func() {
		r.configMutation.Unlock()
		for _, root := range cleared {
			if start != nil {
				start(root)
			}
		}
	}
}

func (r *daemonRebuildRoutes) setPairingRefusals(pairs map[rebuildPair]error, logger *zap.Logger) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setPairingRefusalsLocked(pairs, nil, logger)
}

func earlierRebuildPair(a, b rebuildPair) bool {
	if (a.kind == rebuildWorkspaceFileError) != (b.kind == rebuildWorkspaceFileError) {
		return a.kind == rebuildWorkspaceFileError
	}
	if a.peer != b.peer {
		return a.peer < b.peer
	}
	if a.kind != b.kind {
		return a.kind < b.kind
	}
	return a.root < b.root
}

func firstRebuildPair(pairs map[rebuildPair]error, include func(rebuildPair) bool) (first rebuildPair, refusal error) {
	for pair, err := range pairs {
		if include(pair) && (refusal == nil || earlierRebuildPair(pair, first)) {
			first, refusal = pair, err
		}
	}
	return first, refusal
}

func (r *daemonRebuildRoutes) setPairingRefusalsLocked(pairs map[rebuildPair]error, checked map[string]bool, logger *zap.Logger) (cleared []string) {
	for root, entry := range r.selected {
		// Reload can publish a disabled root before applying its selection.
		// Absence from that check cannot clear the still-selected refusal.
		_, refusal := firstRebuildPair(pairs, func(pair rebuildPair) bool { return pair.root == root })
		if refusal == nil && checked != nil && !checked[root] {
			continue
		}
		if refusal != nil && (entry.pairingErr == nil || refusal.Error() != entry.pairingErr.Error()) {
			logger.Warn("daemon: checked rebuild route refused", zap.String("root", root), zap.Error(refusal))
		}
		if refusal == nil && entry.pairingErr != nil && entry.cancel == nil {
			cleared = append(cleared, root)
		}
		entry.pairingErr = refusal
	}
	return cleared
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
		r.selectionGeneration++
		r.retained[root] = entry
	}
	if next != nil {
		for root, entry := range next.selected {
			if active := r.selected[root]; active != nil {
				active.repo = entry.repo
				continue
			}
			if retained := r.retained[root]; retained != nil {
				retained.repo = entry.repo
				entry = retained
				delete(r.retained, root)
			}
			r.selected[root] = entry
			r.selectionGeneration++
		}
	}
	for pair := range r.pairings {
		if r.selected[pair.root] == nil {
			delete(r.pairings, pair)
		}
	}
	r.setPairingRefusalsLocked(r.pairings, nil, logger)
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
	s.rebuild.startRegistered(root, prefix, loadErr, s.multiIndexer, s.configManager, logger)
}

func (r *daemonRebuildRoutes) startRegistered(root, prefix string, loadErr error, mi *indexer.MultiIndexer, cm *config.ConfigManager, logger *zap.Logger) {
	key := pathkey.CanonicalExistingRoot(root)
	if !r.isSelected(key) {
		return
	}
	meta := mi.GetMetadata(prefix)
	err := loadErr
	switch {
	case err != nil:
	case meta == nil:
		err = fmt.Errorf("repository metadata missing for %q", prefix)
	case !pathkey.EqualPaths(key, pathkey.CanonicalExistingRoot(meta.RootPath)):
		err = fmt.Errorf("registered root %q does not match", meta.RootPath)
	default:
		ctx := r.lifetime
		if ctx == nil {
			ctx = context.Background() // In-process stacks do not have a daemon command.
		}
		r.start(ctx, meta.RootPath, cm.GetRepoConfig(prefix).Index, logger)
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

func (r *daemonRebuildRoutes) markerGeneration() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.selectionGeneration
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
