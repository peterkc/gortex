//go:build darwin || linux

package store_pebble

import (
	"errors"
	"golang.org/x/sys/unix"
)

func supportedFilesystem(path string) error {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return err
	}
	if !localFilesystem(stat) {
		return errors.New("filesystem does not have a supported atomic-replace/directory-sync contract")
	}
	if err := syncDirectory(path); err != nil {
		return errors.Join(errors.New("directory sync is required"), err)
	}
	return nil
}
