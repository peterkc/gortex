package config

import "errors"

// RebuildPairingError refuses Full for a checkout paired with a neighbor.
type RebuildPairingError struct{ Message string }

func (e *RebuildPairingError) Error() string { return e.Message }
func (e *RebuildPairingError) Unwrap() error { return errors.ErrUnsupported }
