package store_pebble

import "golang.org/x/sys/unix"

func localFilesystem(stat unix.Statfs_t) bool {
	// ext, XFS, Btrfs, tmpfs and overlayfs use Linux's same-filesystem rename.
	switch uint64(stat.Type) {
	case 0xef53, 0x58465342, 0x9123683e, 0x01021994, 0x794c7630:
		return true
	}
	return false
}
