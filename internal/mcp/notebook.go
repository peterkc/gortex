package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/persistence"
)

// notebookEntry is a central authored notebook record, partitioned by the
// canonical repository root. Legacy .gortex/notebook/<id>.md files are explicit
// migration sources, not live writable storage.
type notebookEntry struct {
	ID        string
	Title     string
	Tags      []string
	SymbolIDs []string
	Created   time.Time
	Updated   time.Time
	LastUsed  time.Time
	UsedCount uint64
	Body      string
}

// notebookManager binds one repository namespace to the daemon's central
// record interface. Per-root managers share that interface, but keep their
// read/modify/write mutex for concurrent notebook_used calls.
type notebookManager struct {
	mu       sync.Mutex
	sidecar  notebookRecords
	repoKey  string
	loadErr  error
	repoRoot string
	// namespaces is guarded by mu; each value has its own operation mutex.
	namespaces map[string]*notebookManager
	// legacyDir is used only by legacy constructor fixtures. Runtime managers
	// never ingest or rename sources; explicit migration takes source roots.
	legacyDir string
	// ttl applies to LastUsed when set: entries unused for longer
	// than ttl are pruned at save time. 0 disables pruning.
	ttl time.Duration
}

// importLegacyNotebookMD parses a markdown notebook file's contents
// into a sidecar NotebookRow for the one-shot migration.
func importLegacyNotebookMD(id, contents string) (persistence.NotebookRow, bool) {
	e, err := notebookUnmarshal(contents)
	if err != nil {
		return persistence.NotebookRow{}, false
	}
	return persistence.NotebookRow{
		ID:        id,
		Title:     e.Title,
		Body:      e.Body,
		Tags:      e.Tags,
		SymbolIDs: e.SymbolIDs,
		UsedCount: e.UsedCount,
		LastUsed:  e.LastUsed,
		Created:   e.Created,
		Updated:   e.Updated,
	}, true
}

// rowToEntry / entryToRow convert between the public notebookEntry and
// the sidecar NotebookRow.
func rowToEntry(r persistence.NotebookRow) notebookEntry {
	return notebookEntry{
		ID:        r.ID,
		Title:     r.Title,
		Tags:      r.Tags,
		SymbolIDs: r.SymbolIDs,
		Created:   r.Created,
		Updated:   r.Updated,
		LastUsed:  r.LastUsed,
		UsedCount: r.UsedCount,
		Body:      r.Body,
	}
}

func entryToRow(e notebookEntry) persistence.NotebookRow {
	return persistence.NotebookRow{
		ID:        e.ID,
		Title:     e.Title,
		Body:      e.Body,
		Tags:      e.Tags,
		SymbolIDs: e.SymbolIDs,
		UsedCount: e.UsedCount,
		LastUsed:  e.LastUsed,
		Created:   e.Created,
		Updated:   e.Updated,
	}
}

// Save persists a notebook entry. Generates an ID when missing.
// Returns the entry as it landed in the sidecar (id + timestamps set).
//
// Errors when the manager has no backing sidecar — the daemon's
// multi-repo path historically called InitNotebook("") which left the
// manager empty, and the old behaviour was to *silently succeed*: the
// caller got an ID and timestamps back but no entry ever persisted, so
// notebook_list / notebook_find / notebook_show / notebook_used all
// returned empty afterwards. Honest failure beats phantom success.
func (nm *notebookManager) Save(entry notebookEntry) (notebookEntry, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	if nm.sidecar == nil {
		return notebookEntry{}, errors.New("notebook is not initialised")
	}

	if entry.ID == "" {
		entry.ID = newNotebookID()
	}
	now := time.Now().UTC()
	if entry.Created.IsZero() {
		entry.Created = now
	}
	entry.Updated = now

	if err := nm.sidecar.UpsertNotebook(nm.repoKey, entryToRow(entry)); err != nil {
		return entry, fmt.Errorf("write notebook: %w", err)
	}
	// Best-effort TTL prune. Failures don't fail the save — the
	// next call will retry.
	nm.pruneLocked()
	return entry, nil
}

// Get loads a single entry by id. Returns (entry, true) on hit,
// (zero, false) when the entry is missing.
func (nm *notebookManager) Get(id string) (notebookEntry, bool) {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	if nm.sidecar == nil {
		return notebookEntry{}, false
	}
	row, ok := nm.sidecar.GetNotebookRow(nm.repoKey, id)
	if !ok {
		return notebookEntry{}, false
	}
	return rowToEntry(row), true
}

// Delete removes an entry. Missing entries are not errors — callers
// can use Delete unconditionally.
func (nm *notebookManager) Delete(id string) error {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	if nm.sidecar == nil {
		return nil
	}
	return nm.sidecar.DeleteNotebook(nm.repoKey, id)
}

// List returns every entry sorted by Updated DESC. Cheap enough for
// typical notebook sizes (hundreds of entries); the cap at the call
// site keeps responses bounded.
func (nm *notebookManager) List() []notebookEntry {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	return nm.listLocked()
}

func (nm *notebookManager) listLocked() []notebookEntry {
	if nm.sidecar == nil {
		return nil
	}
	rows, err := nm.sidecar.LoadNotebookRows(nm.repoKey)
	if err != nil {
		return nil
	}
	out := make([]notebookEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, rowToEntry(r))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Updated.After(out[j].Updated)
	})
	return out
}

// Find runs a case-insensitive substring scan over Title / Body /
// Tags. Returns matches sorted by Updated DESC. Empty query returns
// every entry (same as List).
func (nm *notebookManager) Find(query string) []notebookEntry {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	all := nm.listLocked()
	if strings.TrimSpace(query) == "" {
		return all
	}
	q := strings.ToLower(query)
	out := make([]notebookEntry, 0, len(all))
	for _, e := range all {
		if strings.Contains(strings.ToLower(e.Title), q) ||
			strings.Contains(strings.ToLower(e.Body), q) {
			out = append(out, e)
			continue
		}
		for _, t := range e.Tags {
			if strings.Contains(strings.ToLower(t), q) {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

// MarkUsed bumps UsedCount + LastUsed for the named entry and
// persists the change. The semantic is "the agent just consulted
// this entry"; that signal also resets the TTL pruner's clock so
// load-bearing entries don't age out.
func (nm *notebookManager) MarkUsed(id string) (notebookEntry, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	if nm.sidecar == nil {
		return notebookEntry{}, fmt.Errorf("notebook is not initialised")
	}
	row, ok := nm.sidecar.GetNotebookRow(nm.repoKey, id)
	if !ok {
		return notebookEntry{}, fmt.Errorf("notebook entry %q not found", id)
	}
	entry := rowToEntry(row)
	entry.UsedCount++
	entry.LastUsed = time.Now().UTC()
	if err := nm.sidecar.UpsertNotebook(nm.repoKey, entryToRow(entry)); err != nil {
		return notebookEntry{}, err
	}
	return entry, nil
}

// pruneLocked removes entries whose LastUsed (or Updated, when never
// used) is older than the TTL via a bounded DELETE on the sidecar.
// Best-effort — a failure is silent so the next call retries.
func (nm *notebookManager) pruneLocked() {
	if nm.sidecar == nil || nm.ttl <= 0 {
		return
	}
	cutoff := time.Now().UTC().Add(-nm.ttl)
	_ = nm.sidecar.NotebookPrune(nm.repoKey, cutoff)
}

// newNotebookID returns a short random hex string suitable for an
// entry id. 16 chars = 8 bytes = ample collision resistance
// for a per-repo notebook.
func newNotebookID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "nb" + hex.EncodeToString(buf[:])
}

// notebookFrontmatterRe matches the YAML-ish frontmatter block at
// the top of a notebook file. The block opens with --- on its own
// line and closes with --- on its own line; everything after is the
// body.
var notebookFrontmatterRe = regexp.MustCompile(`(?s)^---\n(.*?)\n---\n?`)

// notebookMarshal renders an entry as a markdown file: YAML
// frontmatter for metadata + the verbatim body below. Field order
// is stable so re-saves produce byte-identical output when nothing
// material changed.
func notebookMarshal(e notebookEntry) string {
	var b strings.Builder
	b.WriteString("---\n")
	if e.Title != "" {
		fmt.Fprintf(&b, "title: %s\n", yamlEscapeOneLine(e.Title))
	}
	if len(e.Tags) > 0 {
		fmt.Fprintf(&b, "tags: [%s]\n", strings.Join(e.Tags, ", "))
	}
	if len(e.SymbolIDs) > 0 {
		fmt.Fprintf(&b, "symbol_ids: [%s]\n", strings.Join(e.SymbolIDs, ", "))
	}
	if !e.Created.IsZero() {
		fmt.Fprintf(&b, "created: %s\n", e.Created.UTC().Format(time.RFC3339Nano))
	}
	if !e.Updated.IsZero() {
		fmt.Fprintf(&b, "updated: %s\n", e.Updated.UTC().Format(time.RFC3339Nano))
	}
	if !e.LastUsed.IsZero() {
		fmt.Fprintf(&b, "last_used: %s\n", e.LastUsed.UTC().Format(time.RFC3339Nano))
	}
	if e.UsedCount > 0 {
		fmt.Fprintf(&b, "used_count: %d\n", e.UsedCount)
	}
	b.WriteString("---\n\n")
	b.WriteString(e.Body)
	if !strings.HasSuffix(e.Body, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

// notebookUnmarshal parses the frontmatter + body shape written by
// notebookMarshal. Unknown fields are ignored; malformed dates are
// silently skipped (zero-valued in the result).
func notebookUnmarshal(s string) (notebookEntry, error) {
	m := notebookFrontmatterRe.FindStringSubmatchIndex(s)
	if m == nil {
		// No frontmatter — treat entire content as Body.
		return notebookEntry{Body: s}, nil
	}
	header := s[m[2]:m[3]]
	body := s[m[1]:]
	body = strings.TrimLeft(body, "\n")

	entry := notebookEntry{Body: body}
	for _, line := range strings.Split(header, "\n") {
		line = strings.TrimRight(line, "\r")
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "title":
			entry.Title = yamlUnescapeOneLine(v)
		case "tags":
			entry.Tags = parseYAMLInlineList(v)
		case "symbol_ids":
			entry.SymbolIDs = parseYAMLInlineList(v)
		case "created":
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				entry.Created = t
			}
		case "updated":
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				entry.Updated = t
			}
		case "last_used":
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				entry.LastUsed = t
			}
		case "used_count":
			var n uint64
			_, _ = fmt.Sscanf(v, "%d", &n)
			entry.UsedCount = n
		}
	}
	return entry, nil
}

// yamlEscapeOneLine quotes a value when it contains characters that
// would break the simple `key: value` shape on read.
func yamlEscapeOneLine(s string) string {
	if strings.ContainsAny(s, ":#\"\n") {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

func yamlUnescapeOneLine(s string) string {
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		s = s[1 : len(s)-1]
		return strings.ReplaceAll(s, `\"`, `"`)
	}
	return s
}

// parseYAMLInlineList parses the `[a, b, c]` form we emit for tags.
// Tolerates surrounding spaces, missing brackets, and empty strings.
func parseYAMLInlineList(s string) []string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}
