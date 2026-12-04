//go:build !linux

package w3selfeqprobe

import "os/exec"

// RSS is a no-op outside the Linux qualification route.
func RSS(role, event string, cmd *exec.Cmd) error { return nil }
func WorkerHWM() error                          { return nil }
func RecordRSSFailure()                          {}
func CheckRSS() error                            { return nil }
