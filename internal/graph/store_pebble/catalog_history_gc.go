package store_pebble

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/storage"
)

// Guarded by c.mu. Read-only baseline loads never mutate this state.
type catalogHistoryState struct {
	encoding *catalogHistoryEncoding
	durable  map[string]bool
	roots    map[string]map[string]bool
	known    map[string]bool
	pins     map[string]int
	failed   map[int64]bool
	scanned  bool
	ready    bool // all durable request identities have been loaded before collection

	collectionWarned bool
}

func (c *catalog) rememberHistoryFile(name string) {
	if c.history.known == nil {
		c.history.known = map[string]bool{}
	}
	c.history.known[name] = true
}
func (c *catalog) installHistorySnapshot(root string, snapshot *catalogHistorySnapshot, reset bool) {
	if c.history.roots == nil {
		c.history.roots = map[string]map[string]bool{}
	}
	if reset || c.history.durable == nil {
		c.history.durable = map[string]bool{}
	}
	if root != "" {
		c.history.roots[root] = snapshot.pages
	}
	for key := range snapshot.pages {
		c.history.durable[key] = true
	}
	c.history.encoding = snapshot.encoding
}
func (c *catalog) pinHistoryRoot(root string) {
	if root == "" {
		return
	}
	if c.history.pins == nil {
		c.history.pins = map[string]int{}
	}
	c.history.pins[root]++
}
func (c *catalog) releaseHistoryRoot(root string) {
	if c.history.pins[root] <= 1 {
		delete(c.history.pins, root)
	} else {
		c.history.pins[root]--
	}
}

func (c *catalog) historyCollectionRoots() (map[string]bool, error) {
	roots := map[string]bool{}
	add := func(root string) {
		if root != "" {
			roots[root] = true
		}
	}
	add(c.pointer.Active)
	add(c.pointer.Previous)
	for root, count := range c.history.pins {
		if count > 0 {
			add(root)
		}
	}
	for id, g := range c.generations {
		if g.record.Generation == 0 || c.manifest.SealedGenerations[id].Generation != 0 {
			continue
		}
		req := g.record.Request
		if _, published := c.manifest.Operations[req.Operation]; published {
			continue
		}
		if g.attempt != nil && g.attempt.state.Load() == failed {
			continue
		}
		row, found, err := nativeGenerationRow(c.manifest, id, g)
		if err != nil {
			return nil, err
		}
		if found && (row.State == storage.ViewGenerationFailed || row.State == storage.ViewGenerationRetiring) {
			continue
		}
		if g.attempt == nil {
			if c.history.failed == nil {
				c.history.failed = map[int64]bool{}
			}
			ended, checked := c.history.failed[id]
			if !checked {
				// Only an exact durable failure releases a prior owner's request root.
				// Missing, malformed or inaccessible optional markers retain it instead.
				var failure buildFailure
				_, err := readJSON(filepath.Join(c.root, "builds", digest([]byte(req.Operation)), "failure.json"), &failure)
				ended = err == nil && failure.Format == catalogFormat && failure.Operation == req.Operation && failure.InputDigest == g.record.InputDigest
				c.history.failed[id] = ended
			}
			if ended {
				continue
			}
		}
		add(req.Expected.Manifest)
	}
	return roots, nil
}

// The caller holds writeMu and mu after the pointer's parent sync. The durable
// roots are the before-effect reachability fence. Known exact native filenames
// form the deletion inventory, not a glob. A crash can repeat any unlink safely.
func (c *catalog) collectCatalogHistory() error {
	if !c.history.ready {
		return nil
	}
	dir := filepath.Join(c.root, "catalog")
	if !c.history.scanned {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue // an unknown sibling is not a native object to collect
			}
			name := entry.Name()
			for _, suffix := range []string{".history", ".json"} {
				if strings.HasSuffix(name, suffix) && validDigest(strings.TrimSuffix(name, suffix)) {
					c.rememberHistoryFile(name)
				}
			}
		}
		c.history.scanned = true
	}
	roots, err := c.historyCollectionRoots()
	if err != nil {
		return err
	}
	pages := map[string]bool{}
	for root := range roots {
		set, known := c.history.roots[root]
		if !known {
			var manifest catalogManifest
			_, snapshot, err := c.readCatalogManifestSnapshot(filepath.Join(dir, root+".json"), &manifest)
			if err != nil {
				// An unavailable unselected root must not make a healthy current root
				// unavailable. No object is collected until every protected root is known.
				return fmt.Errorf("protected history root %s is unavailable: %w", root, err)
			}
			set = snapshot.pages
			if c.history.roots == nil {
				c.history.roots = map[string]map[string]bool{}
			}
			c.history.roots[root] = set
		}
		for key := range set {
			pages[key] = true
			c.history.durable[key] = true
		}
	}
	var inventory []string
	for _, name := range slices.Sorted(maps.Keys(c.history.known)) {
		keep := false
		if strings.HasSuffix(name, ".history") {
			keep = pages[strings.TrimSuffix(name, ".history")]
		} else {
			keep = roots[strings.TrimSuffix(name, ".json")]
		}
		if keep {
			continue
		}
		path, err := c.ownedPath(filepath.Join("catalog", name))
		if errors.Is(err, os.ErrNotExist) {
			delete(c.history.known, name)
			continue
		}
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("non-regular catalog history object " + name)
		}
		inventory = append(inventory, path)
	}
	remove := os.Remove
	if c.opts.historyRemove != nil {
		remove = c.opts.historyRemove
	}
	for _, path := range inventory {
		if err := remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		name := filepath.Base(path)
		delete(c.history.known, name)
		if strings.HasSuffix(name, ".history") {
			delete(c.history.durable, strings.TrimSuffix(name, ".history"))
		} else {
			delete(c.history.roots, strings.TrimSuffix(name, ".json"))
		}
		c.observeHistoryIO("remove")
	}
	if len(inventory) > 0 {
		return syncDirectory(dir)
	}
	return nil
}

// Reachability cleanup follows the durable effect. Its failure cannot turn a
// committed C result into an indeterminate one or block a healthy owner open.
func (c *catalog) bestEffortCollectCatalogHistory() {
	if err := c.collectCatalogHistory(); err != nil {
		if !c.history.collectionWarned {
			slog.Warn("store_pebble catalog history collection deferred", "cause", err)
			c.history.collectionWarned = true
		}
		return
	}
	c.history.collectionWarned = false
}
