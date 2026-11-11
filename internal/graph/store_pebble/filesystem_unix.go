//go:build darwin || linux

package store_pebble

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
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

// flock belongs to the open file description, unlike fcntl's process-wide
// record locks. A second descriptor cannot bypass it through a path alias.
func lockStore(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}
