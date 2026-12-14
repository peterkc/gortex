package main

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestDaemonRebuildSelectionAndStartBoundaries(t *testing.T) {
	a, b, missing := t.TempDir(), t.TempDir(), t.TempDir()
	routes := newDaemonRebuildRoutes(&config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: a, RebuildFull: true}, {Path: b, RebuildFull: true}, {Path: missing},
	}})
	require.True(t, routes.isSelected(pathkey.CanonicalExistingRoot(a)))
	require.True(t, routes.isSelected(pathkey.CanonicalExistingRoot(b)))
	require.False(t, routes.isSelected(pathkey.CanonicalExistingRoot(missing)))
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	require.NotPanics(t, func() { routes.start(t.Context(), missing, config.IndexConfig{}, logger) })
	routes.start(t.Context(), a, config.IndexConfig{}, logger)
	routes.start(t.Context(), a, config.IndexConfig{}, logger)
	routes.stop(logger)
	require.Len(t, logs.FilterMessage("daemon: checked rebuild route failed").All(), 1, "only one start may open a selected route")
}

func TestDaemonWarmupHonorsRouteAvailabilityAndOptIn(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(map[bool]string{false: "no routes", true: "one route"}[configured], func(t *testing.T) {
			f := newWarmupWALRetryFixture(t, "a", "b")
			f.state.configManager.Global().Repos[0].RebuildFull = true
			if configured {
				f.state.rebuild = newDaemonRebuildRoutes(f.state.configManager.Global())
			}
			stubLoads(t, func(ctx context.Context, entry config.RepoEntry, _ int, real func(context.Context) (string, error)) (string, error) {
				if !configured || entry.Name == "b" {
					return "reconcile", errors.New("Native fixture load refusal")
				}
				return real(ctx)
			})
			core, logs := observer.New(zap.WarnLevel)
			logger := zap.New(core)
			watcher, _ := warmupDaemonStateContext(t.Context(), f.state, logger, func() {}, nil)
			if watcher != nil {
				t.Cleanup(func() { _ = watcher.Stop() })
			}
			f.state.rebuild.stop(logger)
			require.Empty(t, logs.FilterMessage("daemon: skipped checked rebuild route start").All(), "do not enter checked startup without an opted-in route")
			require.Empty(t, logs.FilterMessage("daemon: warmup repo panic recovered").All())
		})
	}
}
