package persistence

import "golang.org/x/sys/unix"

// Policy copied from internal/graph/store_pebble/filesystem_darwin.go:5–7.
func authoredLocalFilesystem(stat unix.Statfs_t) bool {
	name := unix.ByteSliceToString(stat.Fstypename[:])
	return name == "apfs" || name == "hfs"
}
