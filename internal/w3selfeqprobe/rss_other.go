//go:build !linux

package w3selfeqprobe

import "os/exec"

func RSS(role, event string, cmd *exec.Cmd) error { return nil }
func WorkerHWM() error                           { return nil }
func RecordRSSFailure()                           {}
func CheckRSS() error                            { return nil }
