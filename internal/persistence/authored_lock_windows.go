package persistence

import (
	"errors"

	"golang.org/x/sys/windows"
)

func nativeAuthoredLockHeld(err error) bool {
	// Pebble's Windows VFS opens LOCK with no sharing. These are the native
	// errors for another holder, not path or data permission failures.
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
