package store_pebble

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

func writeCatalogTemp(path string, raw []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	return errors.Join(err, f.Close())
}

// History pages and the root share the existing manifest durable boundaries.
// Pages are readable at manifest_write, synced before manifest_sync, and their
// renames are covered by catalog_dir_sync before any pointer can name the root.
// A stopped write leaves only unreferenced objects; it never cleans them up.
func (c *catalog) writeCatalogManifestObjects(name string, raw []byte, pages map[string][]byte) error {
	if len(raw) > maxCatalogBytes {
		return fail(resourceCap, "history manifest", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
	}
	for key, page := range pages {
		if len(page) > maxCatalogBytes {
			return fail(resourceCap, "history page", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
		}
		if !validDigest(key) || digest(page) != key {
			return fail(corruptPayload, "history page", versionRef{}, errors.New("invalid history page content key"))
		}
	}
	dir := filepath.Join(c.root, "catalog")
	var syncPaths []string
	for _, key := range slices.Sorted(maps.Keys(pages)) {
		final, err := c.ownedPath(filepath.Join("catalog", key+".history"))
		if errors.Is(err, os.ErrNotExist) {
			final = filepath.Join(dir, key+".history")
			temp := filepath.Join(dir, ".history-"+name+"-"+key)
			if err := writeCatalogTemp(temp, pages[key]); err != nil {
				return fail(ioFailure, "write history page", versionRef{}, err)
			}
			if err := os.Rename(temp, final); err != nil {
				return fail(ioFailure, "install history page", versionRef{}, err)
			}
		} else if err != nil {
			return fail(corruptPayload, "history page", versionRef{}, err)
		} else if _, err := c.readHistoryPage(key); err != nil {
			return err
		}
		// Even an existing page may be an unacknowledged orphan from a prior
		// process. Confirm its durability before this root can retain it.
		syncPaths = append(syncPaths, final)
	}
	path := filepath.Join(dir, name)
	if err := writeCatalogTemp(path, raw); err != nil {
		return fail(ioFailure, "write history manifest", versionRef{}, err)
	}
	if err := c.point("manifest_write"); err != nil {
		return err
	}
	for _, path := range append(syncPaths, path) {
		f, err := os.Open(path)
		if err != nil {
			return fail(ioFailure, "sync history object", versionRef{}, err)
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return fail(ioFailure, "sync history object", versionRef{}, err)
		}
	}
	return c.point("manifest_sync")
}
