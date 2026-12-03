package p2extra

import "os/exec"

func Process()                { _ = exec.Command("echo", "p2") }
func Command(a, b string) int { return 0 }
func Shadow()                 { _ = Command("echo", "p2") }
func Target()                 {}
func Distractor()             {}

func ThrowsError() error { return nil }
func NoError() string    { return "ok" }
