//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const ownedRouteStopReceipt = "GORTEX_TEST_OWNED_ROUTE_STOP_RECEIPT"

func init() {
	// Only the existing owned daemon subprocess inherits both markers.
	if os.Getenv(firstSearchFixtureEnv) == "" {
		return
	}
	if receipt := os.Getenv(ownedRouteStopReceipt); receipt != "" {
		stopDaemonRebuildRoute = func(route *store_pebble.LiveRoute) error {
			if err := route.Stop(); err != nil {
				return err
			}
			return os.WriteFile(receipt, []byte("stopped\n"), 0600)
		}
	}
}

func TestDaemonShutdownClosesCheckedSearchRoute(t *testing.T) {
	receipt := filepath.Join(t.TempDir(), "checked-route-stopped")
	t.Setenv(ownedRouteStopReceipt, receipt)
	TestRebuildB4FirstSearch(t)
	got, err := os.ReadFile(receipt)
	require.NoError(t, err, "daemon shutdown must close an opened checked route before exit")
	require.Equal(t, "stopped\n", string(got))
}
