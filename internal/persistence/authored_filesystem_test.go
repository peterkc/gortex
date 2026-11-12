//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestAuthoredStoreFilesystemPolicyBeforeDirectoryCreation(t *testing.T) {
	require.False(t, authoredLocalFilesystem(unix.Statfs_t{}), "an unknown filesystem must refuse")
	parent := t.TempDir()
	var stat unix.Statfs_t
	require.NoError(t, unix.Statfs(parent, &stat))
	dir := filepath.Join(parent, "authored")
	store, err := OpenAuthoredStore(dir)
	if authoredLocalFilesystem(stat) {
		require.NoError(t, err)
		require.NoError(t, store.Close())
	} else {
		require.ErrorIs(t, err, ErrAuthoredUnsupportedFilesystem)
		require.Nil(t, store)
		_, err = os.Stat(dir)
		require.ErrorIs(t, err, os.ErrNotExist, "refuse before mkdir, lock creation or a sync probe")
	}
	err = authoredSupportedFilesystem(filepath.Join(parent, "missing", "authored"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestAuthoredStoreForcedFilesystemRefusalBeforeIO(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "authored")
	store, err := openAuthoredStore(dir, func(string) error { return ErrAuthoredUnsupportedFilesystem })
	require.ErrorIs(t, err, ErrAuthoredUnsupportedFilesystem)
	require.Nil(t, store)
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(dir, "LOCK"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
