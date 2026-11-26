//go:build unix

package store_pebble

import "syscall"

func rebuildGuardUsage() (guardUsage, bool) {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		return guardUsage{}, false
	}
	return guardUsage{minor: int64(u.Minflt), user: int64(u.Utime.Sec)*1e9 + int64(u.Utime.Usec)*1000, system: int64(u.Stime.Sec)*1e9 + int64(u.Stime.Usec)*1000}, true
}
