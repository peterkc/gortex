package sample

type MethodOwner struct{}

func (owner *MethodOwner) Touch() { mrMissingCall() }
