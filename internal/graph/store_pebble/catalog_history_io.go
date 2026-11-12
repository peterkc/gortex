package store_pebble

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

func (c *catalog) observeHistoryIO(operation string) {
	if c.opts.historyIO != nil {
		c.opts.historyIO(operation)
	}
}
func (c *catalog) syncHistoryFile(f *os.File) error {
	if err := f.Sync(); err != nil {
		return err
	}
	c.observeHistoryIO("sync")
	return nil
}
func (c *catalog) writeCatalogTemp(path string, raw []byte) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err = f.Write(raw); err != nil {
		return err
	}
	c.observeHistoryIO("write")
	return c.syncHistoryFile(f)
}

// A page's private bytes are synced before its final digest name is installed.
// Root publication retains the existing manifest durable boundaries; the later
// catalog_dir_sync covers every page rename before pointer replacement.
func (c *catalog) writeCatalogManifestObjects(name string, raw []byte, pages map[string][]byte) error {
	if len(raw) > maxCatalogBytes {
		return fail(resourceCap, "history manifest", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
	}
	for _, page := range pages {
		if len(page) > maxCatalogBytes {
			return fail(resourceCap, "history page", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
		}

	}
	dir := filepath.Join(c.root, "catalog")
	for _, key := range slices.Sorted(maps.Keys(pages)) {
		if c.history.durable[key] {
			continue
		}
		final, err := c.ownedPath(filepath.Join("catalog", key+".history"))
		replace := errors.Is(err, os.ErrNotExist)
		if replace {
			final = filepath.Join(dir, key+".history")
		} else if err != nil {
			return fail(corruptPayload, "history page", versionRef{}, err)
		} else {
			_, _, err = c.readHistoryPage(key)
			if err != nil {
				var damaged *damagedObject
				if !errors.As(err, &damaged) {
					return err
				}
				replace = true
			}
		}
		if replace {
			temp := filepath.Join(dir, ".history-"+name+"-"+key)
			if err := c.writeCatalogTemp(temp, pages[key]); err != nil {
				return fail(ioFailure, "write history page", versionRef{}, err)
			}
			if err := os.Rename(temp, final); err != nil {
				return fail(ioFailure, "install history page", versionRef{}, err)
			}
			c.observeHistoryIO("rename")
			if _, _, err := c.readHistoryPage(key); err != nil {
				return err
			}
		} else {
			// An existing valid page may still be an unacknowledged prior orphan.
			f, err := os.Open(final)
			if err != nil {
				return fail(ioFailure, "sync history page", versionRef{}, err)
			}
			if err := errors.Join(c.syncHistoryFile(f), f.Close()); err != nil {
				return fail(ioFailure, "sync history page", versionRef{}, err)
			}
		}
		c.rememberHistoryFile(key + ".history")
	}
	return c.writeObject(dir, name, raw, "manifest_write", "manifest_sync")
}
