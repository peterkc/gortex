//go:build !windows

package persistence

import (
	"errors"
	"os"
	"syscall"
)

func nativeAuthoredLockHeld(err error) bool {
	// Pebble v2.1.7 vfs/file_lock_unix.go returns this exact error for its
	// canonical same-process lock table. A changed message fails closed.
	if err.Error() == "lock held by current process" {
		return true
	}
	// File creation/permission failures carry PathError. Only the following
	// raw fcntl errors from that VFS indicate another process's lock.
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	return errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES)
}
