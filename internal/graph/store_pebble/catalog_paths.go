package store_pebble

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Catalog-owned names are never symlinks. The store root itself can be an
// operator alias; OWNER still enforces one exclusive owner for that inode.
func (c *catalog) ownedPath(relative string) (string, error) {
	if !filepath.IsLocal(relative) {
		return "", fail(corruptPayload, "catalog path", versionRef{}, errors.New("path escapes store root"))
	}
	current := c.root
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fail(corruptPayload, "catalog path", versionRef{}, errors.New("catalog-owned path is a symlink"))
		}
	}
	return current, nil
}
