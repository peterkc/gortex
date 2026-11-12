package persistence

import "golang.org/x/sys/unix"

// Policy copied from internal/graph/store_pebble/filesystem_linux.go:5–13.
func authoredLocalFilesystem(stat unix.Statfs_t) bool {
	switch uint64(stat.Type) {
	case 0xef53, 0x58465342, 0x9123683e, 0x01021994, 0x794c7630:
		return true
	}
	return false
}
