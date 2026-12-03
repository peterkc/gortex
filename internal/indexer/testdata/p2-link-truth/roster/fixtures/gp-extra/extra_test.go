package p2extra
import "testing"
func TestTarget(t *testing.T) { Target() }

func TestUnknown(t *testing.T) {
    var f func()
    if t == nil { f = Target } else { f = Distractor }
    f()
}
