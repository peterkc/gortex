//go:build !darwin && !linux

package store_pebble

import (
	"errors"
)

func supportedFilesystem(string) error {
	return errors.New("atomic replacement and directory sync are supported only on local Darwin/Linux filesystems")
}
