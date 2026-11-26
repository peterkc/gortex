//go:build unix

package resolver

import "syscall"

func diagnosticPageFaults() (int64, int64, error) {
	var u syscall.Rusage
	err := syscall.Getrusage(syscall.RUSAGE_SELF, &u)
	return int64(u.Minflt), int64(u.Majflt), err
}
