//go:build !unix

package store_pebble

func rebuildGuardUsage() (guardUsage, bool) { return guardUsage{}, false }
