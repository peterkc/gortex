//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer"
	"go.uber.org/zap"
)

func TestDaemonRebuildRechecksPublishedWorkspaceBeforeUse(t *testing.T) {
	for _, arm := range []struct{ name, edit, diagnostic string }{
		{"reload_refresh", "workspace: a\n", "shared workspace"},
		{"warmup_backfill", "workspace: a\n", "shared workspace"},
		{"reconcile", "workspace: a\n", "shared workspace"},
		{"track", "workspace: a\n", "shared workspace"},
		{"track_prefix", "workspace: a\n", "shared workspace"},
		{"track_malformed", "workspace: [", ".gortex.yaml"},
	} {
		t.Run(arm.name, func(t *testing.T) {
			startupPublicationEnv(t)
			f := newSwitchFixture(t)
			f.configure(t, true, false)
			path := filepath.Join(f.b, ".gortex.yaml")
			require.NoError(t, os.WriteFile(path, []byte("workspace: b\n"), 0o600))
			tracking := arm.name == "track" || arm.name == "track_prefix" || arm.name == "track_malformed"
			if tracking {
				cm, err := config.NewConfigManager(config.DefaultGlobalConfigPath())
				require.NoError(t, err)
				removed, err := cm.Global().RemoveRepoAndSaveIfPresent(f.b)
				require.NoError(t, err)
				require.True(t, removed)
			}
			logger := zap.NewNop()
			state, err := buildDaemonState(logger)
			require.NoError(t, err)
			t.Cleanup(func() {
				state.rebuild.stop(logger)
				require.NoError(t, state.shared.Close())
			})
			cm, mi := state.configManager, state.multiIndexer
			entry := config.RepoEntry{Path: f.b, Name: "b"}
			if arm.name == "reload_refresh" || arm.name == "warmup_backfill" {
				_, err = mi.TrackRepoCtx(t.Context(), entry)
				require.NoError(t, err)
			}
			_, err = state.rebuild.pin(t.Context(), f.a)
			require.ErrorIs(t, err, store_pebble.ErrStaleBase, "A is selected, not paired")

			edited := make(chan error, 1)
			edit := func() { edited <- os.WriteFile(path, []byte(arm.edit), 0o600) }
			var beforeRepublish func(string)
			if arm.name == "track_prefix" {
				state.rebuild.afterTrackCheckForTest = edit
			} else if arm.name == "reload_refresh" {
				// ReloadChecked has read the old value. ApplyReload will read
				// again when RefreshRepoConfigs republishes B's settings.
				cm.BeforeReloadPublishForTest = edit
			} else {
				// Track/reconcile prefix preparation, or the completed Track
				// before backfill, has published the harmless value. Edit
				// just before the next read and publication.
				beforeRepublish = func(root string) {
					if root == f.b {
						edit()
					}
				}
			}
			atUse, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			hold := func(root string) {
				if root == f.b {
					close(atUse)
					<-resume
				}
			}
			if arm.name == "track_prefix" {
				mi.SetOnRepoTracked(func(_, root string) { hold(root) })
			} else {
				mi.SetWorkspacePublishHooksForTest(beforeRepublish, hold)
			}
			var jobs sync.WaitGroup
			t.Cleanup(func() { release(); jobs.Wait() })
			finished := make(chan error, 1)
			file, err := os.Stat(filepath.Join(f.b, "probe.go"))
			require.NoError(t, err)
			jobs.Go(func() {
				var err error
				switch {
				case arm.name == "reload_refresh":
					c := &realController{configManager: cm, lifecycle: state.lifecycle, multiIndexer: mi, rebuild: state.rebuild, logger: logger}
					_, err = c.Reload(t.Context())
				case arm.name == "warmup_backfill":
					_, _, _, err = mi.BackfillWorkspaceSlugsWithImpact()
				case arm.name == "reconcile":
					_, err = mi.ReconcileRepoCtx(t.Context(), entry, map[string]int64{"probe.go": file.ModTime().UnixNano()})
				case tracking:
					_, err = state.lifecycle.Register(t.Context(), entry, indexer.TrackSourceMCP)
				}
				finished <- err
			})
			awaitTrackReload(t, atUse)
			require.NoError(t, awaitTrackReload(t, edited))
			published := cm.PublishedWorkspace("b", f.b)
			if arm.name == "track_malformed" {
				require.Error(t, published.Err)
				require.Equal(t, "b", published.Config.Workspace, "publish retains the last good parse")
			} else {
				require.NoError(t, published.Err)
				require.Equal(t, "a", published.Config.Workspace)
			}
			_, err = state.rebuild.pin(t.Context(), f.a)
			var refusal *config.RebuildPairingError
			require.ErrorAs(t, err, &refusal, "A must refuse before the path uses the published workspace")
			require.Contains(t, refusal.Error(), arm.diagnostic)
			release()
			require.NoError(t, awaitTrackReload(t, finished))
		})
	}
}
