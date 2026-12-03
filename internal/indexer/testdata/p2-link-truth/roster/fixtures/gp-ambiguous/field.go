package p2ambiguous

type Config struct{ Lane string }
type Evidence struct{ Lane string }

func Unknown(c MissingOwner) {
	c.Lane = "value"
	_ = c.Lane
}

type Broken struct{ MissingOwner }

func UnknownResult() MissingOwner   { panic("incomplete fixture") }
func UnknownType(c MissingOwner)    {}
func UnknownValue()                 { _ = MissingOwner{} }
func UnknownChannel(c MissingOwner) { c.Channel <- "value"; _ = <-c.Channel }
func UnknownReference()             { _ = Foreign }
func UnknownFlow(c MissingOwner)    { value := c.Lane; _ = value }
func UnknownCapture()               { f := func() { _ = Foreign }; _ = f }
