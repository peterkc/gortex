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
	"go.uber.org/zap"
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
			c := &realController{configManager: state.configManager, lifecycle: state.lifecycle, multiIndexer: state.multiIndexer, rebuild: state.rebuild, rebuildCtx: t.Context(), logger: logger}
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
			require.Empty(t, rebuildPairingRefusals(gc, func(entry config.RepoEntry) config.WorkspaceObservation {
				return config.WorkspaceObservation{Config: state.configManager.LastGoodWorkspace(config.ResolvePrefix(entry), entry.Path)}
			}), "the final config must not pair a Full root")
			state.rebuild.configMutation.Lock()
			pending := len(state.rebuild.pendingTracks)
			state.rebuild.configMutation.Unlock()
			require.Zero(t, pending)
		})
	}
}

func TestDaemonRebuildTrackRefreshesWorkspaceSnapshotAfterAdd(t *testing.T) {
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
		require.Equal(t, rev, cm.Revision(), "adding in place does not change the manager epoch")
	})
	release, err := routes.admitTrack(cm, config.RepoEntry{Path: t.TempDir(), Name: "unrelated"})
	if release != nil {
		defer release()
	}
	var refusal *config.RebuildPairingError
	require.ErrorAs(t, err, &refusal, "Track must re-read config for the repository added after the snapshot")
	require.Contains(t, err.Error(), "shared workspace")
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
		return routes.checkReindexWorkspace(cm, f.a, observed, zap.NewNop())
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
