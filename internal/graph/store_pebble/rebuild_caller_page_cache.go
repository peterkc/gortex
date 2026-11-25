package store_pebble

import (
	"fmt"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

// Disposable v3 experiment: the frontier exclusively owns this cache and
// must reset it after each precommit page. Cached full nodes are read-only.
// It is separate from the candidate reader: these nodes come directly from
// the working row and are not candidate-canonicalized.
const (
	rebuildCallerCacheBytes   = 16 << 20
	rebuildCallerCacheEntries = 896 // one Swiss-map table, also bounded by charge
)

type RebuildCallerPageStats struct {
	CallerReads         uint64 `json:"caller_reads"`
	CallerLogicalBytes  uint64 `json:"caller_logical_bytes"`
	CallerPhysicalReads uint64 `json:"caller_physical_reads"`
	CallerPhysicalBytes uint64 `json:"caller_physical_bytes"`
	CallerElapsedNS     int64  `json:"caller_elapsed_ns"`
	ImportScans         uint64 `json:"import_scans"`
	ImportLogicalRows   uint64 `json:"import_logical_rows"`
	ImportLogicalBytes  uint64 `json:"import_logical_bytes"`
	ImportPhysicalRows  uint64 `json:"import_physical_rows"`
	ImportPhysicalBytes uint64 `json:"import_physical_bytes"`
	ImportElapsedNS     int64  `json:"import_elapsed_ns"`
	FullHits            uint64 `json:"full_hits"`
	LightHits           uint64 `json:"light_hits"`
	Bypassed            uint64 `json:"bypassed"`
	PeakRetainedBytes   int64  `json:"peak_retained_bytes"`
	PeakEntries         int    `json:"peak_entries"`
}

type rebuildCallerCacheKey struct {
	id    string
	light bool
}

type rebuildCallerCacheEntry struct {
	node        *graph.Node
	rawBytes    int
	fingerprint [32]byte
}

type rebuildCallerPageCache struct {
	stats    *RebuildCallerPageStats
	enabled  bool
	entries  map[rebuildCallerCacheKey]rebuildCallerCacheEntry
	retained int64
}

// WithDiagnosticCallerCache attaches accounting and optionally page-local
// reuse to this copy of the working view. Normal views have neither.
func (v RebuildView) WithDiagnosticCallerCache(stats *RebuildCallerPageStats, enabled bool) RebuildView {
	v.callerPage = &rebuildCallerPageCache{stats: stats, enabled: enabled}
	return v
}

func (v RebuildView) ResetDiagnosticCallerPage() error {
	c := v.callerPage
	if c == nil {
		return nil
	}
	entries := c.entries
	c.entries, c.retained = nil, 0
	for key, entry := range entries {
		if entry.node == nil {
			continue
		}
		digest, err := v3Fingerprint(entry.node)
		if err != nil || digest != entry.fingerprint {
			return fmt.Errorf("%w: cached raw caller %q mutated", ErrRebuildView, key.id)
		}
	}
	return nil
}

// read is invoked inside the ordinary snapshot read (including the outer
// cancellation and mutation-error checks). For the light import path the
// logical value charge is debited before decoding or returning a hit, just
// as it is on the uncached path. A cached light read never satisfies a full
// read: light decoding deliberately does not parse metadata.
func (c *rebuildCallerPageCache) read(snap *pebble.Snapshot, id string, key []byte, light bool, chargeValue func(int) error) (*graph.Node, error) {
	cacheKey := rebuildCallerCacheKey{id: id, light: light}
	entry, hit := c.entries[cacheKey]
	if !hit && light {
		entry, hit = c.entries[rebuildCallerCacheKey{id: id}]
	}
	applyCharge := func(n int) error {
		if light {
			return chargeValue(n)
		}
		c.stats.CallerLogicalBytes += uint64(n)
		return nil
	}
	if hit {
		if light {
			c.stats.LightHits++
		} else {
			c.stats.FullHits++
		}
		if err := applyCharge(entry.rawBytes); err != nil {
			return nil, err
		}
		if light && entry.node != nil && entry.node.Meta != nil {
			// A successful full decode also proves the light framing; the
			// import scan uses only the ID and file path, never metadata.
			node := *entry.node
			node.Meta = nil
			return &node, nil
		}
		return entry.node, nil
	}
	if light {
		c.stats.ImportPhysicalRows++
		c.stats.ImportPhysicalBytes += uint64(len(key))
	} else {
		c.stats.CallerPhysicalReads++
		c.stats.CallerPhysicalBytes += uint64(len(key))
	}
	node, err := pendingGet(snap, key, func(raw []byte) (*graph.Node, error) {
		entry.rawBytes = len(raw)
		if light {
			c.stats.ImportPhysicalBytes += uint64(len(raw))
		} else {
			c.stats.CallerPhysicalBytes += uint64(len(raw))
		}
		if err := applyCharge(len(raw)); err != nil {
			return nil, err
		}
		if light {
			return decodeNodeLight(raw)
		}
		return decodeNode(raw)
	})
	if err != nil {
		return nil, err
	}
	// The original caller still checks key identity and import ownership on
	// every path. Do not admit a malformed identity into the cache.
	if !c.enabled || (node != nil && node.ID != id) {
		return node, nil
	}
	size := int64(len(id)) + 256 // conservative per-entry bookkeeping estimate
	if c.entries == nil {
		size += 2048 // first map allocation and growth slack
	}
	if len(c.entries) >= rebuildCallerCacheEntries || size > rebuildCallerCacheBytes-c.retained {
		c.stats.Bypassed++
		return node, nil
	}
	charge := V3NodeCharge(node)
	if charge > rebuildCallerCacheBytes-c.retained-size {
		// Also bypass values for which the charge walk cannot prove a bound.
		c.stats.Bypassed++
		return node, nil
	}
	size += charge
	if node != nil {
		digest, err := v3Fingerprint(node)
		if err != nil {
			// An uncheckable value still takes the ordinary raw read path.
			c.stats.Bypassed++
			return node, nil
		}
		entry.fingerprint = digest
	}
	if c.entries == nil {
		c.entries = make(map[rebuildCallerCacheKey]rebuildCallerCacheEntry)
	}
	entry.node = node
	c.entries[cacheKey] = entry
	c.retained += size
	c.stats.PeakRetainedBytes = max(c.stats.PeakRetainedBytes, c.retained)
	c.stats.PeakEntries = max(c.stats.PeakEntries, len(c.entries))
	return node, nil
}

func (c *rebuildCallerPageCache) startCaller() func() {
	c.stats.CallerReads++
	start := time.Now()
	return func() { c.stats.CallerElapsedNS += time.Since(start).Nanoseconds() }
}
