package p2

func Pair(x,y string) string { return x+y }
func Alternate(x,y string) string { return y+x }
func Count(xs []string) int { return 1 }

type Config struct { Lane string }
type Evidence struct { Lane string }
type Budget struct { Lane []string }

type Runner interface { Run() }
type Worker struct {}
type Wrapper struct { Worker }
type Other struct {}
func (Worker) Run() {}
func (Other) Run() {}
func Typed(w Worker) Worker { return w }
func NewWorker() Runner { return Worker{} }
func Dispatch(r Runner) { r.Run() }
func Direct(w Worker) { w.Run() }
func Fields(c Config, budgets []Budget, value string) string {
    c.Lane = value
    for _, b := range budgets {
        b.Lane = []string{value}
        _ = b.Lane
    }
    return c.Lane
}
func Concurrency(a string, c chan string, choose bool, d chan string) {
    f := func() string { return a }
    _ = f()
    go Pair(a,a)
    c <- a
    _ = <-c
    channel := c
    if choose { channel = d }
    channel <- a
}

type ChanOwner struct { Channel chan string }
func MemberChannel(c ChanOwner, value string) {
    c.Channel <- value
    _ = <-c.Channel
}
