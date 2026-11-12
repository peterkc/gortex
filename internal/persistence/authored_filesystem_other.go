//go:build !darwin && !linux

package persistence

func authoredSupportedFilesystem(string) error { return ErrAuthoredUnsupportedPlatform }
