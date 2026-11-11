package store_pebble

import "golang.org/x/sys/unix"

func localFilesystem(stat unix.Statfs_t) bool {
	name := unix.ByteSliceToString(stat.Fstypename[:])
	return name == "apfs" || name == "hfs"
}
