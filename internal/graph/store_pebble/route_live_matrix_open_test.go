package store_pebble

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiveRouteOpenChecksDirectoryIdentityAndVerifier(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	verify := func(context.Context, string, Witness) error { return nil }
	route, err := OpenLiveRoute(dir, identity, verify)
	require.NoError(t, err, "the supported host opens a valid route")
	require.NoError(t, route.Stop())

	t.Chdir(t.TempDir())
	sep := string(filepath.Separator)
	badDir := dir + sep + "." + sep + "noncanonical"
	badRoot := identity.Root + sep + "." + sep + "noncanonical"
	for _, tc := range []struct {
		name   string
		dir    string
		edit   func(*RouteCheckoutIdentity)
		verify func(context.Context, string, Witness) error
	}{
		{name: "relative directory", dir: "relative", verify: verify},
		{name: "noncanonical directory", dir: badDir, verify: verify},
		{name: "relative identity root", dir: dir, edit: func(id *RouteCheckoutIdentity) { id.Root = filepath.Base(id.Root) }, verify: verify},
		{name: "noncanonical identity root", dir: dir, edit: func(id *RouteCheckoutIdentity) { id.Root = badRoot }, verify: verify},
		{name: "empty ref", dir: dir, edit: func(id *RouteCheckoutIdentity) { id.Ref = "" }, verify: verify},
		{name: "empty commit", dir: dir, edit: func(id *RouteCheckoutIdentity) { id.Commit = "" }, verify: verify},
		{name: "no verifier", dir: dir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := identity
			if tc.edit != nil {
				tc.edit(&id)
			}
			route, err := OpenLiveRoute(tc.dir, id, tc.verify)
			if route != nil {
				t.Cleanup(func() { require.NoError(t, route.Stop()) })
			}
			require.ErrorIs(t, err, errInvalidRecord, "reject exactly this invalid input")
			require.Nil(t, route, "no route may be opened")
		})
	}
}

func TestLiveRouteOpenReturnsCatalogFailure(t *testing.T) {
	dir, identity := liveRouteFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "catalog"), []byte("not a catalog directory"), 0o600))
	route, err := OpenLiveRoute(dir, identity, func(context.Context, string, Witness) error { return nil })
	require.Error(t, err, "catalog open failure must not be hidden")
	require.Nil(t, route)
}
