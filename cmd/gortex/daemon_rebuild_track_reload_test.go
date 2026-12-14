//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestDaemonRebuildFailedReloadKeepsSelection(t *testing.T) {
	startupPublicationEnv(t)
	f := newSwitchFixture(t)
	f.configure(t, false, false)
	logger := zap.NewNop()
	state, err := buildDaemonState(logger)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.shared.Close()) })
	fault := errors.New("injected checkout reload failure")
	c := &realController{configManager: state.configManager, lifecycle: state.lifecycle, multiIndexer: state.multiIndexer, rebuild: state.rebuild, logger: logger,
		applyReloadForTest: func(context.Context) (indexer.ReloadResult, error) { return indexer.ReloadResult{}, fault }}
	f.configure(t, true, false)
	_, err = c.Reload(t.Context())
	require.ErrorIs(t, err, fault)
	require.False(t, state.rebuild.isSelected(f.a), "failed application must not select a new route")
}

func TestDaemonRebuildReindexKeepsRefusalUntilDisableApplies(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, true)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	logger := zap.NewNop()
	routes := newDaemonRebuildRoutes(cm.Global())
	routes.pairings = rebuildPairingRefusals(rebuildPairingRepos(cm.Global()), func(repo rebuildPairingRepo) config.WorkspaceObservation {
		return observeRebuildWorkspace(repo.RepoEntry)
	})
	routes.setPairingRefusals(routes.pairings, logger)
	f.configure(t, false, true)
	fault := errors.New("injected reload failure after publish")
	c := &realController{configManager: cm, lifecycle: &indexer.CheckoutLifecycle{}, rebuild: routes, logger: logger,
		applyReloadForTest: func(context.Context) (indexer.ReloadResult, error) {
			require.False(t, cm.Global().FindRepoByPath(f.a).RebuildFull, "published config already disables A")
			cm.LoadWorkspaceConfigChecked("b", f.b, func(value config.WorkspaceObservation) func() {
				return routes.checkWorkspacePairing(cm, config.RepoEntry{Path: f.b, Name: "b"}, func() config.WorkspaceObservation { return value }, logger, nil)
			})
			_, err := routes.pin(t.Context(), f.a)
			require.ErrorIs(t, err, errors.ErrUnsupported, "the still-selected A must keep refusing during reload")
			return indexer.ReloadResult{}, fault
		}}
	_, err = c.Reload(t.Context())
	require.ErrorIs(t, err, fault)
	require.True(t, routes.isSelected(f.a))
	_, err = routes.pin(t.Context(), f.a)
	require.ErrorIs(t, err, errors.ErrUnsupported, "failed application must keep A refusing")
}

func TestDaemonRebuildReloadRefusesNewPairWhileDisabling(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	fault := errors.New("injected application failure")
	applied := false
	c := &realController{configManager: cm, lifecycle: &indexer.CheckoutLifecycle{}, rebuild: routes, logger: zap.NewNop(),
		applyReloadForTest: func(context.Context) (indexer.ReloadResult, error) {
			applied = true
			return indexer.ReloadResult{}, fault
		}}
	f.configure(t, false, true)
	_, err = c.Reload(t.Context())
	require.ErrorIs(t, err, errors.ErrUnsupported, "a still-selected root must reject a newly paired reload before apply can fail")
	require.Contains(t, err.Error(), "apply the disable or removal in a separate reload")
	require.False(t, applied)
	require.True(t, routes.isSelected(f.a))
	require.True(t, cm.Global().FindRepoByPath(f.a).RebuildFull)
	require.Empty(t, cm.Global().FindRepoByPath(f.b).Workspace)

	c.applyReloadForTest = func(context.Context) (indexer.ReloadResult, error) { return indexer.ReloadResult{}, nil }
	c.multiIndexer = indexer.NewMultiIndexer(nil, nil, nil, cm, zap.NewNop())
	routes.pairings = map[rebuildPair]error{
		{root: f.a, peer: f.b, kind: "shared workspace"}: &config.RebuildPairingError{Message: "existing pairing"},
	}
	_, err = c.Reload(t.Context())
	require.NoError(t, err, "disable can retain a known pairing")
	require.False(t, routes.isSelected(f.a))
	f.configure(t, true, true)
	_, err = c.Reload(t.Context())
	require.ErrorIs(t, err, errors.ErrUnsupported, "a disabled pair cannot be grandfathered into re-enable")
}

func TestDaemonRebuildWorkspaceSnapshotSkipsDefaultAndReusesRoster(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, false, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := &daemonRebuildRoutes{}
	canonical, reads, values := 0, 0, 0
	routes.canonicalSnapshotReposForTest = func(entries []config.RepoEntry) []rebuildPairingRepo {
		canonical++
		return canonicalPairingRepos(entries)
	}
	routes.readPairingWorkspaceForTest = func(entry config.RepoEntry) config.WorkspaceObservation {
		reads++
		return observeRebuildWorkspace(entry)
	}
	b := config.RepoEntry{Path: f.b, Name: "b"}
	check := func() {
		routes.checkWorkspacePairing(cm, b, func() config.WorkspaceObservation {
			values++
			return config.WorkspaceObservation{}
		}, zap.NewNop(), nil)()
	}
	check()
	require.Zero(t, canonical, "default recheck must not canonicalize the roster")
	require.Zero(t, reads, "default recheck must not read files")
	require.Zero(t, values)
	f.configure(t, true, false)
	require.NoError(t, cm.Reload())
	check()
	check()
	require.Equal(t, 1, canonical, "same roster revision must reuse canonical roots")
	require.Equal(t, 2, reads, "bootstrap reads happen once per unpublished root")
	require.Equal(t, 2, values)
}

func TestDaemonRebuildRecheckRefreshesPendingTrack(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	third := config.RepoEntry{Path: pathkey.CanonicalExistingRoot(t.TempDir()), Name: "third"}
	release, err := routes.admitTrack(cm, third)
	require.NoError(t, err)
	defer release()
	require.NoError(t, os.WriteFile(filepath.Join(third.Path, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
	cm.LoadWorkspaceConfig("third", third.Path)
	logger := zap.NewNop()
	routes.checkWorkspacePairing(cm, third, func() config.WorkspaceObservation { return cm.PublishedWorkspace("third", third.Path) }, logger, nil)()
	_, err = routes.pin(t.Context(), f.a)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	require.Nil(t, cm.Global().FindRepoByPath(third.Path), "Track is still pending")
	b := config.RepoEntry{Path: f.b, Name: "b"}
	routes.checkWorkspacePairing(cm, b, func() config.WorkspaceObservation { return config.WorkspaceObservation{} }, logger, nil)()
	_, err = routes.pin(t.Context(), f.a)
	require.ErrorIs(t, err, errors.ErrUnsupported, "another recheck must keep the pending Track's published pairing")
}

func TestDaemonRebuildStartRegisteredHonorsDaemonCancellation(t *testing.T) {
	startupPublicationEnv(t)
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	logger := zap.NewNop()
	state, err := buildDaemonState(logger)
	require.NoError(t, err)
	t.Cleanup(func() {
		state.rebuild.stop(logger)
		require.NoError(t, state.shared.Close())
	})
	_, err = state.multiIndexer.TrackRepoCtx(t.Context(), config.RepoEntry{Path: f.a, Name: "a"})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	state.rebuild.lifetime = ctx
	state.rebuild.startRegistered(f.a, "a", nil, state.multiIndexer, state.configManager, logger)
	state.rebuild.mu.RLock()
	start := state.rebuild.selected[f.a].cancel
	state.rebuild.mu.RUnlock()
	require.Nil(t, start, "a cancelled daemon must not start a checked route")
}

func TestDaemonRebuildPairingRetainsPublishedAliasObservation(t *testing.T) {
	for _, arm := range []string{"alias", "alternate_prefix"} {
		t.Run(arm, func(t *testing.T) {
			f := newSwitchFixture(t)
			root, prefix := f.b, "b"
			if arm == "alias" {
				f.b = filepath.Join(f.root, "alias-b")
				require.NoError(t, os.Symlink(root, f.b))
			} else {
				prefix = "b@alternate"
			}
			f.configure(t, true, false)
			cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
			require.NoError(t, err)
			routes := newDaemonRebuildRoutes(cm.Global())
			logger := zap.NewNop()
			check := func(entry config.RepoEntry, value func() config.WorkspaceObservation) {
				routes.checkWorkspacePairing(cm, entry, value, logger, nil)()
			}
			a := config.RepoEntry{Path: f.a, Name: "a"}
			check(a, func() config.WorkspaceObservation { return config.WorkspaceObservation{} })
			require.NoError(t, os.WriteFile(filepath.Join(root, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
			cm.LoadWorkspaceConfig(prefix, root)
			check(config.RepoEntry{Path: root, Name: prefix}, func() config.WorkspaceObservation { return cm.PublishedWorkspace(prefix, root) })
			_, err = routes.pin(t.Context(), f.a)
			require.ErrorIs(t, err, errors.ErrUnsupported)
			check(a, func() config.WorkspaceObservation { return config.WorkspaceObservation{} })
			_, err = routes.pin(t.Context(), f.a)
			require.ErrorIs(t, err, errors.ErrUnsupported, "a peer recheck must keep the published pairing")
		})
	}
}

func TestDaemonRebuildStartRegisteredAcceptsCanonicalAlias(t *testing.T) {
	startupPublicationEnv(t)
	f := newSwitchFixture(t)
	root := f.a
	f.a = filepath.Join(f.root, "alias-a")
	require.NoError(t, os.Symlink(root, f.a))
	f.configure(t, true, false)
	logger := zap.NewNop()
	state, err := buildDaemonState(logger)
	require.NoError(t, err)
	t.Cleanup(func() {
		state.rebuild.stop(logger)
		require.NoError(t, state.shared.Close())
	})
	_, err = state.multiIndexer.TrackRepoCtx(t.Context(), config.RepoEntry{Path: f.a, Name: "a"})
	require.NoError(t, err)
	require.Equal(t, f.a, state.multiIndexer.GetMetadata("a").RootPath, "the live registration keeps the alias")
	state.rebuild.lifetime = t.Context()
	state.rebuild.startRegistered(root, "a", nil, state.multiIndexer, state.configManager, logger)
	state.rebuild.mu.RLock()
	start := state.rebuild.selected[root].cancel
	state.rebuild.mu.RUnlock()
	require.NotNil(t, start, "a cleared canonical key must start its registered alias")
}

func TestDaemonRebuildReloadRefusesNewPairWhileRemoving(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	applied := false
	c := &realController{configManager: cm, lifecycle: &indexer.CheckoutLifecycle{}, rebuild: routes, logger: zap.NewNop(),
		applyReloadForTest: func(context.Context) (indexer.ReloadResult, error) {
			applied = true
			return indexer.ReloadResult{}, errors.New("injected application failure")
		}}
	f.configure(t, false, true)
	fresh, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	removed, err := fresh.Global().RemoveRepoAndSaveIfPresent(f.a)
	require.NoError(t, err)
	require.True(t, removed)
	_, err = c.Reload(t.Context())
	require.ErrorIs(t, err, errors.ErrUnsupported, "a removed but still-selected root must reject the new pairing before apply")
	require.Contains(t, err.Error(), "apply the disable or removal in a separate reload")
	require.False(t, applied)
	require.True(t, routes.isSelected(f.a))
	require.NotNil(t, cm.Global().FindRepoByPath(f.a))
}

func TestDaemonRebuildTrackSeesConcurrentPublishedWorkspaceError(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	path := filepath.Join(f.a, ".gortex.yaml")
	require.NoError(t, os.WriteFile(path, []byte("workspace: a\n"), 0o600))
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	cm.LoadWorkspaceConfig("a", f.a)
	routes := newDaemonRebuildRoutes(cm.Global())
	routes.afterWorkspaceSnapshotForTest = sync.OnceFunc(func() {
		revision := cm.Revision()
		require.NoError(t, os.WriteFile(path, []byte("workspace: ["), 0o600))
		cm.LoadWorkspaceConfig("a", f.a)
		require.Equal(t, revision, cm.Revision(), "only the published read error changed")
	})
	release, err := routes.admitTrack(cm, config.RepoEntry{Path: t.TempDir(), Name: "third"})
	if release != nil {
		defer release()
	}
	require.ErrorIs(t, err, errors.ErrUnsupported, "Track must not miss a published read error after the snapshot")
	require.Contains(t, err.Error(), path)
}

func TestDaemonRebuildUnselectedRefreshKeepsPendingTrackObservation(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, false, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := &daemonRebuildRoutes{}
	third := config.RepoEntry{Path: pathkey.CanonicalExistingRoot(t.TempDir()), Name: "third"}
	release, err := routes.admitTrack(cm, third)
	require.NoError(t, err)
	defer release()
	require.NoError(t, os.WriteFile(filepath.Join(third.Path, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
	cm.LoadWorkspaceConfig(third.Name, third.Path)
	routes.checkWorkspacePairing(cm, third, func() config.WorkspaceObservation {
		return cm.PublishedWorkspace(third.Name, third.Path)
	}, zap.NewNop(), nil)()
	f.configure(t, true, false)
	c := &realController{configManager: cm, rebuild: routes, logger: zap.NewNop()}
	_, err = c.Reload(t.Context())
	require.ErrorIs(t, err, errors.ErrUnsupported, "enable must see the pending Track's published workspace")
	require.False(t, cm.Global().FindRepoByPath(f.a).RebuildFull)
}

func TestDaemonRebuildFailedDisableStillChecksNewPair(t *testing.T) {
	for _, arm := range []string{"track", "reindex"} {
		t.Run(arm, func(t *testing.T) {
			f := newSwitchFixture(t)
			f.configure(t, true, false)
			aConfig := filepath.Join(f.a, ".gortex.yaml")
			cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
			require.NoError(t, err)
			routes := newDaemonRebuildRoutes(cm.Global())
			logger := zap.NewNop()
			fault := errors.New("injected reload apply failure")
			c := &realController{configManager: cm, lifecycle: &indexer.CheckoutLifecycle{}, rebuild: routes, logger: logger,
				applyReloadForTest: func(context.Context) (indexer.ReloadResult, error) { return indexer.ReloadResult{}, fault }}
			f.configure(t, false, false)
			_, err = c.Reload(t.Context())
			require.ErrorIs(t, err, fault)
			require.True(t, routes.isSelected(f.a))
			require.False(t, cm.Global().FindRepoByPath(f.a).RebuildFull)
			require.NoError(t, os.WriteFile(aConfig, []byte("workspace: shared-after-disable\n"), 0o600))
			peer := config.RepoEntry{Path: f.b, Name: "b"}
			if arm == "track" {
				peer = config.RepoEntry{Path: t.TempDir(), Name: "third"}
			}
			require.NoError(t, os.WriteFile(filepath.Join(peer.Path, ".gortex.yaml"), []byte("workspace: shared-after-disable\n"), 0o600))
			if arm == "track" {
				release, err := routes.admitTrack(cm, peer)
				if release != nil {
					defer release()
				}
				require.ErrorIs(t, err, errors.ErrUnsupported, "Track must check the still-selected root")
				return
			}
			cm.LoadWorkspaceConfigChecked(peer.Name, peer.Path, func(observed config.WorkspaceObservation) func() {
				return routes.checkWorkspacePairing(cm, peer, func() config.WorkspaceObservation { return observed }, logger, nil)
			})
			_, err = routes.pin(t.Context(), f.a)
			require.ErrorIs(t, err, errors.ErrUnsupported, "reindex must refuse a still-selected root that gains a pairing")
		})
	}
}

func TestDaemonRebuildEmptyRosterRechecksPendingTrack(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	third := config.RepoEntry{Path: pathkey.CanonicalExistingRoot(t.TempDir()), Name: "third"}
	release, err := routes.admitTrack(cm, third)
	require.NoError(t, err)
	defer release()
	fault := errors.New("injected reload apply failure")
	logger := zap.NewNop()
	c := &realController{configManager: cm, lifecycle: &indexer.CheckoutLifecycle{}, rebuild: routes, logger: logger,
		applyReloadForTest: func(context.Context) (indexer.ReloadResult, error) { return indexer.ReloadResult{}, fault }}
	require.NoError(t, os.WriteFile(config.DefaultGlobalConfigPath(), []byte("repos: []\n"), 0o600))
	_, err = c.Reload(t.Context())
	require.ErrorIs(t, err, fault)
	require.Empty(t, cm.Global().ReposSnapshot())
	require.True(t, routes.isSelected(f.a))
	require.NoError(t, os.WriteFile(filepath.Join(third.Path, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
	cm.LoadWorkspaceConfig(third.Name, third.Path)
	routes.checkWorkspacePairing(cm, third, func() config.WorkspaceObservation {
		return cm.PublishedWorkspace(third.Name, third.Path)
	}, logger, nil)()
	require.Contains(t, routes.pairings, rebuildPair{root: f.a, peer: third.Path, kind: "shared workspace"})
	require.Len(t, routes.pairings, 1, "the published observation belongs to the pending root, not an empty path")
	_, err = routes.pin(t.Context(), f.a)
	require.ErrorIs(t, err, errors.ErrUnsupported)
}

func TestDaemonRebuildRemovedRootUsesOwnWorkspace(t *testing.T) {
	for _, arm := range []string{"unpublished", "published_alias"} {
		t.Run(arm, func(t *testing.T) {
			f := newSwitchFixture(t)
			root := f.a
			if arm == "published_alias" {
				f.a = filepath.Join(f.root, "alias-a")
				require.NoError(t, os.Symlink(root, f.a))
			}
			f.configure(t, true, false)
			cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
			require.NoError(t, err)
			routes := newDaemonRebuildRoutes(cm.Global())
			require.NoError(t, os.WriteFile(filepath.Join(root, ".gortex.yaml"), []byte("workspace: b\n"), 0o600))
			if arm == "published_alias" {
				cm.LoadWorkspaceConfig("a", root)
				// The last applied route still holds the alias. A published but
				// unapplied configuration keeps the same root with another spelling.
				f.a = root
				f.configure(t, false, false)
				require.NoError(t, cm.Reload())
			}
			f.configure(t, false, false)
			candidate, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
			require.NoError(t, err)
			removed, err := candidate.Global().RemoveRepoAndSaveIfPresent(f.a)
			require.NoError(t, err)
			require.True(t, removed)
			c := &realController{configManager: cm, rebuild: routes, logger: zap.NewNop()}
			_, err = c.Reload(t.Context())
			require.ErrorIs(t, err, errors.ErrUnsupported, "the still-selected root's workspace can introduce a new pair")
		})
	}
}

func TestDaemonRebuildTrackRereadsUnpublishedPeer(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	routes.checkWorkspacePairing(cm, config.RepoEntry{Path: f.a, Name: "a"}, func() config.WorkspaceObservation {
		return config.WorkspaceObservation{}
	}, zap.NewNop(), nil)()
	require.NoError(t, os.WriteFile(filepath.Join(f.a, ".gortex.yaml"), []byte("workspace: ["), 0o600))
	release, err := routes.admitTrack(cm, config.RepoEntry{Path: t.TempDir(), Name: "another"})
	if release != nil {
		defer release()
	}
	require.ErrorIs(t, err, errors.ErrUnsupported, "Track must reread a previously cached but unpublished selected peer")
	require.Contains(t, err.Error(), f.a)
}

func TestDaemonRebuildWorkspaceSnapshotReadsOutsideCacheLock(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	assertUnlocked := func(t *testing.T, routes *daemonRebuildRoutes) {
		t.Helper()
		require.True(t, routes.snapshotMu.TryLock(), "workspace I/O must not hold the cache lock")
		routes.snapshotMu.Unlock()
	}
	t.Run("canonical", func(t *testing.T) {
		routes := newDaemonRebuildRoutes(cm.Global())
		routes.canonicalSnapshotReposForTest = func(entries []config.RepoEntry) []rebuildPairingRepo {
			assertUnlocked(t, routes)
			return canonicalPairingRepos(entries)
		}
		routes.canonicalSnapshot(cm, cm.Global(), cm.Global().RepoRevision())
	})
	t.Run("workspace_read", func(t *testing.T) {
		routes := newDaemonRebuildRoutes(cm.Global())
		routes.readPairingWorkspaceForTest = func(entry config.RepoEntry) config.WorkspaceObservation {
			assertUnlocked(t, routes)
			return observeRebuildWorkspace(entry)
		}
		for _, track := range []bool{false, true} {
			routes.workspaceSnapshot(cm, cm.Global(), track)
		}
	})
}

func TestDaemonRebuildWorkspaceSnapshotDoesNotInstallStaleRoster(t *testing.T) {
	for _, arm := range []string{"canonical", "fallback"} {
		t.Run(arm, func(t *testing.T) {
			f := newSwitchFixture(t)
			f.configure(t, true, false)
			cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
			require.NoError(t, err)
			gc := cm.Global()
			routes := newDaemonRebuildRoutes(gc)
			revision := gc.RepoRevision()
			add := sync.OnceFunc(func() {
				require.NoError(t, gc.AddRepo(config.RepoEntry{Path: t.TempDir(), Name: "added"}))
			})
			if arm == "canonical" {
				routes.canonicalSnapshotReposForTest = func(entries []config.RepoEntry) []rebuildPairingRepo {
					add()
					return canonicalPairingRepos(entries)
				}
				routes.canonicalSnapshot(cm, gc, revision)
				require.Nil(t, routes.snapshotConfig, "do not install canonical roots for a changed roster")
			} else {
				routes.readPairingWorkspaceForTest = func(entry config.RepoEntry) config.WorkspaceObservation {
					add()
					return observeRebuildWorkspace(entry)
				}
				routes.workspaceSnapshot(cm, gc, false)
				require.Same(t, gc, routes.snapshotConfig, "the canonical snapshot was installed before the read")
				require.Equal(t, revision, routes.snapshotRevision)
				require.Empty(t, routes.snapshotFallback, "do not install a workspace read after the roster changes")
			}
			require.Greater(t, gc.RepoRevision(), revision)
			repos, _ := routes.workspaceSnapshot(cm, gc, false)
			require.Len(t, repos, 3, "the next check must see the new repository")
			require.Equal(t, gc.RepoRevision(), routes.snapshotRevision)
		})
	}
}

func TestDaemonRebuildReloadReadErrorOmitsSeparateReloadHint(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	f.configure(t, false, false)
	path := filepath.Join(f.b, ".gortex.yaml")
	require.NoError(t, os.WriteFile(path, []byte("workspace: ["), 0o600))
	c := &realController{configManager: cm, rebuild: routes, logger: zap.NewNop()}
	_, err = c.Reload(t.Context())
	var refusal *config.RebuildPairingError
	require.ErrorAs(t, err, &refusal)
	require.Contains(t, err.Error(), path)
	require.NotContains(t, err.Error(), "apply the disable or removal in a separate reload")
}

func TestDaemonRebuildTrackReloadAdmission(t *testing.T) {
	for _, arm := range []string{"disable_during_track", "track_first", "reload_first", "reload_check_first"} {
		t.Run(arm, func(t *testing.T) {
			startupPublicationEnv(t)
			t.Setenv("GORTEX_TOOLS", "full")
			f := newSwitchFixture(t)
			f.configure(t, arm == "disable_during_track", false)
			makeRepo := func(name string) string {
				root := filepath.Join(f.root, name)
				require.NoError(t, os.Mkdir(root, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(root, "probe.go"), []byte("package probe\nfunc TrackProbe() {}\n"), 0o600))
				firstSearchGit(t, root, "init", "-q", "-b", "main")
				firstSearchGit(t, root, "add", ".")
				firstSearchGit(t, root, "commit", "-q", "-m", "track candidate")
				return root
			}
			tracked := makeRepo("track")
			switch arm {
			case "track_first", "reload_check_first":
				require.NoError(t, os.WriteFile(filepath.Join(tracked, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
			case "reload_first":
				require.NoError(t, os.WriteFile(filepath.Join(tracked, ".gortex.yaml"), []byte("workspace: shared-track\n"), 0o600))
			}
			logger := zap.NewNop()
			state, err := buildDaemonState(logger)
			require.NoError(t, err)
			t.Cleanup(func() {
				state.rebuild.stop(logger)
				require.NoError(t, state.shared.Close())
			})
			_, err = state.lifecycle.ApplyReload(t.Context())
			require.NoError(t, err)
			// Use the real daemon controller and the built stack's MCP handler.
			// The hook holds the real indexing producer before it can register.
			c := &realController{configManager: state.configManager, lifecycle: state.lifecycle, multiIndexer: state.multiIndexer, rebuild: state.rebuild, logger: logger}
			blocked := tracked
			if arm == "reload_first" {
				blocked = makeRepo("other")
			}
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			hold := func() { close(entered); <-resume }
			switch arm {
			case "track_first":
				state.rebuild.afterTrackCheckForTest = hold
			case "reload_check_first":
				state.configManager.BeforeReloadPublishForTest = hold
			default:
				state.multiIndexer.SetOnRepoTracked(func(_, root string) {
					if root == blocked {
						hold()
					}
				})
			}
			trackReply := make(chan []byte, 1)
			reloadReply := make(chan error, 1)
			var jobs sync.WaitGroup
			t.Cleanup(func() { release(); jobs.Wait() })
			frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "track_repository", "arguments": map[string]any{"path": tracked, "name": "track", "format": "json"}}})
			require.NoError(t, err)
			track := func() {
				jobs.Go(func() {
					reply, _ := json.Marshal(state.mcpServer.MCPServer().HandleMessage(t.Context(), frame))
					trackReply <- reply
				})
			}
			reload := func() {
				jobs.Go(func() { _, err := c.Reload(t.Context()); reloadReply <- err })
			}
			if arm == "reload_check_first" {
				f.configure(t, true, false)
				reload()
				awaitTrackReload(t, entered)
				requireRebuildMutationLocked(t, state.rebuild)
				track()
				release()
				require.NoError(t, awaitTrackReload(t, reloadReply))
				require.Contains(t, string(awaitTrackReload(t, trackReply)), "unsupported")
				require.Nil(t, state.multiIndexer.GetMetadata("track"))
			} else if arm == "reload_first" {
				f.configure(t, true, false)
				newFull := makeRepo("new-full")
				require.NoError(t, os.WriteFile(filepath.Join(newFull, ".gortex.yaml"), []byte("workspace: shared-track\n"), 0o600))
				path := config.DefaultGlobalConfigPath()
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				data = append(data, fmt.Sprintf("  - path: %q\n    name: other\n  - path: %q\n    name: new-full\n    rebuild_full: true\n", blocked, newFull)...)
				require.NoError(t, os.WriteFile(path, data, 0o600))
				reload()
				awaitTrackReload(t, entered)
				configured := state.configManager.Global().FindRepoByPath(newFull)
				require.NotNil(t, configured, "reload has published the selected repository")
				require.True(t, configured.RebuildFull)
				require.Empty(t, configured.Workspace, "pairing is declared only in the repository file")
				require.Nil(t, state.multiIndexer.GetMetadata("new-full"), "reload has not registered the selected repository yet")
				require.Nil(t, state.configManager.LastGoodWorkspace("new-full", newFull), "the selected repository workspace is not cached yet")
				track()
				body := awaitTrackReload(t, trackReply)
				require.Contains(t, string(body), "unsupported", "pairing track must refuse while reload is still applying")
				require.Contains(t, string(body), switchPairingDiagnostic)
				release()
				require.NoError(t, awaitTrackReload(t, reloadReply))
				require.Nil(t, state.multiIndexer.GetMetadata("track"))
				require.NotNil(t, state.multiIndexer.GetMetadata("other"))
				require.NotNil(t, state.multiIndexer.GetMetadata("new-full"))
			} else {
				track()
				awaitTrackReload(t, entered)
				require.Nil(t, state.multiIndexer.GetMetadata("track"))
				require.Len(t, state.configManager.Global().ReposSnapshot(), 2, "pending track is not yet configured")
				f.configure(t, arm == "track_first", false)
				if arm == "track_first" {
					requireRebuildMutationLocked(t, state.rebuild)
				}
				reload()
				if arm == "track_first" {
					release()
					err := awaitTrackReload(t, reloadReply)
					require.True(t, errors.Is(err, errors.ErrUnsupported), "pending track must make the pairing reload refuse: %v", err)
				} else {
					require.NoError(t, awaitTrackReload(t, reloadReply), "disable must finish before the indexing barrier is released")
				}
				require.False(t, state.rebuild.isSelected(f.a))
				release()
				body := awaitTrackReload(t, trackReply)
				require.Contains(t, string(body), "tracked", "%s", body)
				require.NotNil(t, state.multiIndexer.GetMetadata("track"))
			}
			gc := state.configManager.Global()
			require.Empty(t, rebuildPairingRefusals(rebuildPairingRepos(gc), func(entry rebuildPairingRepo) config.WorkspaceObservation {
				return config.WorkspaceObservation{Config: state.configManager.LastGoodWorkspace(config.ResolvePrefix(entry.RepoEntry), entry.Path)}
			}), "the final config must not pair a Full root")
			state.rebuild.configMutation.Lock()
			pending := len(state.rebuild.pendingTracks)
			state.rebuild.configMutation.Unlock()
			require.Zero(t, pending)
		})
	}
}

func TestDaemonRebuildReindexRefreshesWorkspaceSnapshotAfterAdd(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	gc, rev := cm.Global(), cm.Revision()
	routes := newDaemonRebuildRoutes(gc)
	added := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(added, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
	routes.afterWorkspaceSnapshotForTest = sync.OnceFunc(func() {
		require.NoError(t, gc.AddRepo(config.RepoEntry{Path: added, Name: "added"}))
		require.Same(t, gc, cm.Global())
	})
	logger := zap.NewNop()
	cm.LoadWorkspaceConfigChecked("b", f.b, func(observed config.WorkspaceObservation) func() {
		return routes.checkWorkspacePairing(cm, config.RepoEntry{Path: f.b, Name: "b"}, func() config.WorkspaceObservation { return observed }, logger, nil)
	})
	_, err = routes.pin(t.Context(), f.a)
	var refusal *config.RebuildPairingError
	require.ErrorAs(t, err, &refusal, "reindex must re-read config for the repository added after the snapshot")
	require.Contains(t, err.Error(), "shared workspace")
	require.Greater(t, cm.Revision(), rev)
}

func TestDaemonRebuildTrackChecksOnlyPairsItAdds(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	require.NoError(t, os.WriteFile(filepath.Join(f.b, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
	third := config.RepoEntry{Path: t.TempDir(), Name: "third"}
	release, err := routes.admitTrack(cm, third)
	require.NoError(t, err, "an unrelated Track must not refuse an unrecorded A+B pairing")
	release()
	require.NoError(t, os.WriteFile(filepath.Join(third.Path, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
	_, err = routes.admitTrack(cm, third)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	require.Contains(t, err.Error(), third.Path)
}

func TestDaemonRebuildMalformedSelectedWorkspaceRefusesNewPeer(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	fault := filepath.Join(f.a, ".gortex.yaml")
	require.NoError(t, os.WriteFile(fault, []byte("workspace: ["), 0o600))
	global := config.DefaultGlobalConfigPath()
	cm, err := config.NewConfigManager(global)
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	routes.pairings = rebuildPairingRefusals(rebuildPairingRepos(cm.Global()), func(repo rebuildPairingRepo) config.WorkspaceObservation {
		return observeRebuildWorkspace(repo.RepoEntry)
	})
	third := config.RepoEntry{Path: t.TempDir(), Name: "third"}
	require.NoError(t, os.WriteFile(filepath.Join(third.Path, ".gortex.yaml"), []byte("workspace: a\n"), 0o600))
	for range 32 {
		_, err = routes.admitTrack(cm, third)
		require.ErrorIs(t, err, errors.ErrUnsupported)
		require.Contains(t, err.Error(), fault)
	}
	data, err := os.ReadFile(global)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(global, append(data, fmt.Appendf(nil, "  - path: %q\n    name: third\n", third.Path)...), 0o600))
	c := &realController{configManager: cm, rebuild: routes, logger: zap.NewNop()}
	for range 32 {
		_, err = c.Reload(t.Context())
		require.ErrorIs(t, err, errors.ErrUnsupported, "adding C must not reuse the recorded A+B error")
		require.Contains(t, err.Error(), fault)
	}
	require.Nil(t, cm.Global().FindRepoByPath(third.Path))
}

func TestDaemonRebuildPairingReportsStablePeer(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	routes := &daemonRebuildRoutes{selected: map[string]*daemonRebuildRoute{"a": {}}}
	first := &config.RebuildPairingError{Message: "B may pair with A"}
	pairs := map[rebuildPair]error{
		{root: "a", peer: "b", kind: rebuildWorkspaceFileError}: first,
		{root: "a", peer: "c", kind: rebuildWorkspaceFileError}: &config.RebuildPairingError{Message: "C may pair with A"},
		{root: "a", peer: "b", kind: "shared workspace"}:        &config.RebuildPairingError{Message: "B shares a workspace with A"},
	}
	for range 32 {
		routes.setPairingRefusals(pairs, logger)
		_, err := routes.pin(t.Context(), "a")
		require.ErrorIs(t, err, first)
	}
	require.Len(t, logs.All(), 1, "an unchanged reported refusal must not log again")
}

func TestDaemonRebuildPairingUsesCanonicalSnapshot(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(b, alias))
	entries := rebuildPairingRepos(&config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: a, Name: "a", RebuildFull: true}, {Path: alias, Name: "b", Workspace: "a"},
	}})
	require.NoError(t, os.Remove(alias))
	pairs := rebuildPairingRefusals(entries, func(rebuildPairingRepo) config.WorkspaceObservation { return config.WorkspaceObservation{} })
	require.Contains(t, pairs, rebuildPair{root: entries[0].root, peer: entries[1].root, kind: "shared workspace"})
}

func TestDaemonRebuildReindexRefusesPairingWithPendingTrack(t *testing.T) {
	f := newSwitchFixture(t)
	f.configure(t, true, false)
	cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
	require.NoError(t, err)
	routes := newDaemonRebuildRoutes(cm.Global())
	pending := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(pending, ".gortex.yaml"), []byte("workspace: pending\n"), 0o600))
	release, err := routes.admitTrack(cm, config.RepoEntry{Path: pending, Name: "pending"})
	require.NoError(t, err)
	defer release()
	require.Len(t, cm.Global().ReposSnapshot(), 2, "the admitted Track has not registered yet")
	_, err = routes.pin(t.Context(), f.a)
	require.ErrorIs(t, err, store_pebble.ErrStaleBase)

	require.NoError(t, os.WriteFile(filepath.Join(f.a, ".gortex.yaml"), []byte("workspace: pending\n"), 0o600))
	cm.LoadWorkspaceConfigChecked("a", f.a, func(observed config.WorkspaceObservation) func() {
		return routes.checkWorkspacePairing(cm, config.RepoEntry{Path: f.a, Name: "a"}, func() config.WorkspaceObservation { return observed }, zap.NewNop(), nil)
	})
	_, err = routes.pin(t.Context(), f.a)
	var refusal *config.RebuildPairingError
	require.ErrorAs(t, err, &refusal, "the reindex pairs with the pending Track and must refuse selected reads")
	require.Contains(t, err.Error(), "shared workspace")
}

func requireRebuildMutationLocked(t *testing.T, rebuild *daemonRebuildRoutes) {
	t.Helper()
	if rebuild.configMutation.TryLock() {
		rebuild.configMutation.Unlock()
		t.Fatal("config mutation lock must span the check and write")
	}
}

func awaitTrackReload[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("track or reload did not finish at the barrier")
		var zero T
		return zero
	}
}
