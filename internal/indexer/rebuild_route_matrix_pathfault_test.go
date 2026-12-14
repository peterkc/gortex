package indexer

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestObserveRebuildCheckoutPreservesRootAndMarkerIOErrors(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("tests Unix directory search permissions as a non-root user")
	}
	t.Run("root is a file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		_, want := os.OpenRoot(path)
		require.Error(t, want)
		id, err := ObserveRebuildCheckout(t.Context(), path)
		require.Zero(t, id)
		var wantPath, gotPath *os.PathError
		require.ErrorAs(t, want, &wantPath)
		require.ErrorAs(t, err, &gotPath)
		require.Equal(t, wantPath.Err.Error(), gotPath.Err.Error())
		require.NotErrorIs(t, err, store_pebble.ErrStaleBase)
	})
	t.Run("checkout cannot be searched", func(t *testing.T) {
		path := t.TempDir()
		require.NoError(t, os.Chmod(path, 0o400))
		t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0o700)) })
		id, err := ObserveRebuildCheckout(t.Context(), path)
		require.Zero(t, id)
		require.ErrorIs(t, err, os.ErrPermission)
		require.NotErrorIs(t, err, store_pebble.ErrStaleBase)
	})
}

func TestObserveRebuildCheckoutRefusesWorktreeMovedDuringGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses an executable shell fixture")
	}
	parent := pathkey.CanonicalExistingRoot(t.TempDir())
	root := filepath.Join(parent, "checkout")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o700))
	fixture := t.TempDir()
	t.Setenv("PATH", fixture+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, os.WriteFile(filepath.Join(fixture, "git"), []byte(`#!/bin/sh
case "$3:$4" in
  rev-parse:--show-toplevel) printf '%s\n\ntrue\n' "$2" ;;
  symbolic-ref:-q) printf 'refs/heads/main\n' ;;
  rev-parse:--verify)
    mv "$2" "$2.moved" || exit 3
    printf '0123456789012345678901234567890123456789\n'
    ;;
  *) exit 99 ;;
esac
`), 0o700))
	id, err := ObserveRebuildCheckout(t.Context(), root)
	require.Zero(t, id)
	require.ErrorIs(t, err, ErrBuildInputChanged)
	require.ErrorIs(t, err, store_pebble.ErrStaleBase)
}
