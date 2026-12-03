package p2

import (
    "os"
    alias "example.test/p2/real/item"
)

func Flow(a, b string, unknown func(string, string) string, choose bool) string {
    Pair(a,b); Pair(b,a)
    Pair(a,a); Pair(a,b)
    r := Pair(a,b)
    s := a
    _ = s
    _ = alias.Pair(a,b)
    _ = unknown(a,b)
    f := Pair
    _ = f(a,b)
    g := Pair
    if choose { g = Alternate }
    _ = g(a,b)
    return r
}

func Env(key string) {
    os.Getenv("P2_A"); os.Getenv("P2_B"); os.Getenv("P2_C")
    os.Getenv("P2_NEUTRAL")
    os.Getenv(key)
}

func Builtin(xs []string) int {
    return len(xs)
}
func Shadow(len func([]string) int, xs []string) int {
    return len(xs)
}
func LocalShadow(xs []string) int {
    len := Count
    return len(xs)
}

func FlowUnknown(unknown func(string, string) string, a, b string) string {
    r := unknown(a,b)
    go unknown(a,b)
    return r
}
