//go:build darwin || linux

package persistence

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// The Statfs policy comes from internal/graph/store_pebble/filesystem_unix.go:11–18.
// Check an existing mount point itself; for a new store check its required parent.
func authoredSupportedFilesystem(path string) error {
	var stat unix.Statfs_t
	err := unix.Statfs(path, &stat)
	if errors.Is(err, os.ErrNotExist) {
		err = unix.Statfs(filepath.Dir(path), &stat)
	}
	if err != nil {
		return err
	}
	if !authoredLocalFilesystem(stat) {
		return ErrAuthoredUnsupportedFilesystem
	}
	return nil
}
