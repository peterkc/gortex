package indexer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRebuildRouteLogsLateExitAndPreservesCaptureOpenError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the live route and shell fixture require Unix")
	}
	root := filepath.Join(t.TempDir(), "checkout")
	require.NoError(t, os.Mkdir(root, 0o700))
	builderGit(t, root, "init", "-b", "trial")
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.ts"), []byte("export function RouteTarget() { return 1; }\n"), 0o600))
	builderGit(t, root, "add", "main.ts")
	builderGit(t, root, "-c", "user.name=Gortex", "-c", "user.email=gortex@example.invalid", "commit", "-qm", "source")
	identity, err := ObserveRebuildCheckout(t.Context(), root)
	require.NoError(t, err)
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	wrapper := filepath.Join(t.TempDir(), "worker")
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\n\"$@\" || exit $?\nexit 9\n"), 0o700))
	args := []string{exe, "-test.run=^TestRebuildBuildChildEntry$", "--"}
	state := t.TempDir()
	open := func(removeCheckout bool) *store_pebble.LiveRoute {
		route, err := store_pebble.OpenLiveRoute(state, identity, func(ctx context.Context, path string, w store_pebble.Witness) error {
			if err := VerifyRebuildFrozenInputs(ctx, path, w); err != nil {
				return err
			}
			if removeCheckout {
				return os.Rename(root, root+".moved")
			}
			return nil
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, route.Stop()) })
		return route
	}
	cfg := config.Default().Index
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	first := open(false)
	require.NoError(t, StartRebuildRoute(t.Context(), first, root, cfg, logger, wrapper, args, t.TempDir()))
	warnings := logs.FilterMessage("rebuild worker or cleanup fault after checked publication").All()
	require.Len(t, warnings, 1, "a worker exit after the final ACK is a warning, not a publication failure")
	require.Contains(t, warnings[0].ContextMap()["error"], "exit status 9")
	require.NoError(t, first.Stop())

	second := open(true)
	err = StartRebuildRoute(t.Context(), second, root, cfg, logger, wrapper, args, t.TempDir())
	require.ErrorIs(t, err, os.ErrNotExist, "source open must preserve the error from the moved checkout")
}

func TestRebuildCheckoutHEADClassifiesStatusOneOnlyWithoutStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses an executable shell fixture")
	}
	path := t.TempDir()
	t.Setenv("PATH", path+string(os.PathListSeparator)+os.Getenv("PATH"))
	git := filepath.Join(path, "git")
	for _, tc := range []struct {
		name, script string
		stale        bool
	}{{"detached", "exit 1", true}, {"logged failure", "echo failed >&2; exit 1", false}} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(git, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o700))
			out, err := readRebuildCheckoutHEAD(t.Context(), path, 4096, "symbolic-ref", "-q", "HEAD")
			require.Empty(t, out)
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "preserve Git's exit status")
			require.Equal(t, 1, exit.ExitCode())
			if tc.stale {
				require.ErrorIs(t, err, store_pebble.ErrStaleBase)
			} else {
				require.NotErrorIs(t, err, store_pebble.ErrStaleBase, "status 1 with stderr is still a command failure")
			}
		})
	}
}
