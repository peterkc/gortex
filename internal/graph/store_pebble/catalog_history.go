package store_pebble

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Logical maps remain materialized. Stable key-hash prefixes split leaves, so
// an insertion cannot shift later page boundaries. Each branch has <=16 children.
const historyPageBytes = 16 << 10
const historyPageFanout = 64

type catalogHistoryEntry struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
	hash  string
	size  int
}
type catalogHistoryChild struct {
	First  string `json:"first"`
	Digest string `json:"digest"`
}
type catalogHistoryPage struct {
	Format   int                   `json:"format"`
	Entries  []catalogHistoryEntry `json:"entries,omitempty"`
	Children []catalogHistoryChild `json:"children,omitempty"`
}
type catalogHistoryValue struct {
	value any
	entry catalogHistoryEntry
}
type catalogHistoryChunk struct {
	page catalogHistoryPage
	raw  []byte
	key  string
}
type catalogHistoryEncoding struct {
	values        map[string]catalogHistoryValue
	chunks        map[string]catalogHistoryChunk
	encodedValues int
	encodedPages  int
}
type catalogHistorySnapshot struct {
	pages    map[string]bool
	encoding *catalogHistoryEncoding
}

func newHistoryEncoding() *catalogHistoryEncoding {
	return &catalogHistoryEncoding{values: map[string]catalogHistoryValue{}, chunks: map[string]catalogHistoryChunk{}}
}
func prepareHistoryEntry(entry *catalogHistoryEntry) error {
	if entry.hash == "" {
		entry.hash = digest([]byte(entry.Key))
	}
	if entry.size == 0 {
		raw, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		entry.size = len(raw)
	}
	return nil
}
func historyRecordKey(key string) bool {
	if !strings.HasPrefix(key, nativeCatalogPrefix) {
		return false
	}
	kind, _, found := strings.Cut(strings.TrimPrefix(key, nativeCatalogPrefix), "/")
	if !found {
		return false
	}
	switch kind {
	case "ref-build", "ref-token", "generation", "recovered-generation", "withdrawn-producer":
		return true
	default:
		return false
	}
}
func marshalCatalogHistory(m catalogManifest) ([]byte, map[string][]byte, error) {
	raw, pages, _, err := marshalCatalogHistoryCached(m, nil)
	return raw, pages, err
}
func marshalCatalogHistoryCached(m catalogManifest, previous *catalogHistoryEncoding) ([]byte, map[string][]byte, *catalogHistoryEncoding, error) {
	wire := cloneManifest(m)
	next := newHistoryEncoding()
	var entries []catalogHistoryEntry
	add := func(key string, value any) error {
		var entry catalogHistoryEntry
		if previous != nil {
			if prior, found := previous.values[key]; found && reflect.DeepEqual(prior.value, value) {
				entry = prior.entry
			}
		}
		if entry.Key == "" {
			raw, err := json.Marshal(value)
			if err != nil {
				return err
			}
			next.encodedValues++
			entry = catalogHistoryEntry{Key: key, Value: raw}
			if err := prepareHistoryEntry(&entry); err != nil {
				return err
			}
		}
		entries = append(entries, entry)
		next.values[key] = catalogHistoryValue{value: value, entry: entry}
		return nil
	}
	for key, row := range m.Records {
		if historyRecordKey(key) {
			if err := add("r:"+key, row); err != nil {
				return nil, nil, nil, err
			}
			delete(wire.Records, key)
		}
	}
	for key, value := range m.Operations {
		if err := add("o:"+key, value); err != nil {
			return nil, nil, nil, err
		}
	}
	for key, value := range m.Attachments {
		if err := add("a:"+key, attachmentReference(value)); err != nil {
			return nil, nil, nil, err
		}
	}
	for key, value := range m.PublishedInputs {
		if err := add("i:"+key, value); err != nil {
			return nil, nil, nil, err
		}
	}
	for key, value := range m.PublishedSources {
		if err := add("s:"+key, value); err != nil {
			return nil, nil, nil, err
		}
	}
	for id, value := range m.SealedGenerations {
		if err := add("g:"+strconv.FormatInt(id, 10), value); err != nil {
			return nil, nil, nil, err
		}
	}
	for key, value := range m.CleanupFences {
		if err := add("f:"+key, value); err != nil {
			return nil, nil, nil, err
		}
	}
	clear(wire.SealedGenerations)
	clear(wire.CleanupFences)
	clear(wire.Operations)
	clear(wire.Attachments)
	clear(wire.PublishedInputs)
	clear(wire.PublishedSources)
	root, objects, err := packCatalogHistoryCached(entries, previous, next)
	if err != nil {
		return nil, nil, nil, err
	}
	wire.HistoryRoot = root
	raw, err := json.Marshal(wire)
	return raw, objects, next, err
}
func packCatalogHistory(entries []catalogHistoryEntry) (string, map[string][]byte, error) {
	return packCatalogHistoryCached(entries, nil, newHistoryEncoding())
}
func packCatalogHistoryCached(entries []catalogHistoryEntry, previous, next *catalogHistoryEncoding) (string, map[string][]byte, error) {
	for i := range entries {
		if err := prepareHistoryEntry(&entries[i]); err != nil {
			return "", nil, err
		}
	}
	slices.SortFunc(entries, func(a, b catalogHistoryEntry) int {
		if n := cmp.Compare(a.hash, b.hash); n != 0 {
			return n
		}
		return cmp.Compare(a.Key, b.Key)
	})
	objects := map[string][]byte{}
	put := func(page catalogHistoryPage, first, prefix string) (catalogHistoryChild, error) {
		var chunk catalogHistoryChunk
		found := false
		if previous != nil {
			chunk, found = previous.chunks[prefix]
		}
		if !found || !reflect.DeepEqual(chunk.page, page) {
			raw, err := json.Marshal(page)
			if err != nil {
				return catalogHistoryChild{}, err
			}
			next.encodedPages++
			chunk = catalogHistoryChunk{page: page, raw: raw, key: digest(raw)}
		}
		next.chunks[prefix] = chunk
		objects[chunk.key] = chunk.raw
		return catalogHistoryChild{First: first, Digest: chunk.key}, nil
	}
	var pack func([]catalogHistoryEntry, int) (catalogHistoryChild, error)
	pack = func(group []catalogHistoryEntry, depth int) (catalogHistoryChild, error) {
		size := 64
		for _, entry := range group {
			size += entry.size + 1
		}
		prefix := group[0].hash[:depth]
		if size <= historyPageBytes || len(group) == 1 || depth == 64 {
			return put(catalogHistoryPage{Format: catalogFormat, Entries: group}, group[0].hash, prefix)
		}
		var children []catalogHistoryChild
		for start := 0; start < len(group); {
			end := start + 1
			for end < len(group) && group[end].hash[depth] == group[start].hash[depth] {
				end++
			}
			child, err := pack(group[start:end], depth+1)
			if err != nil {
				return catalogHistoryChild{}, err
			}
			children = append(children, child)
			start = end
		}
		return put(catalogHistoryPage{Format: catalogFormat, Children: children}, group[0].hash, prefix)
	}
	if len(entries) == 0 {
		return "", objects, nil
	}
	root, err := pack(entries, 0)
	return root.Digest, objects, err
}

func decodeHistoryValue[T any](raw []byte) (T, error) {
	var value T
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return value, errors.New("history value has trailing data")
	}
	return value, nil
}

func installHistoryValue[T any](target map[string]T, key string, raw []byte) error {
	if key == "" {
		return errors.New("empty history key")
	}
	if _, found := target[key]; found {
		return errors.New("duplicate history key")
	}
	value, err := decodeHistoryValue[T](raw)
	if err == nil {
		target[key] = value
	}
	return err
}

func applyHistoryEntry(m *catalogManifest, entry catalogHistoryEntry) error {
	if len(entry.Key) < 3 || entry.Key[1] != ':' {
		return errors.New("invalid history namespace")
	}
	key := entry.Key[2:]
	switch entry.Key[0] {
	case 'r':
		if !historyRecordKey(key) {
			return errors.New("invalid archived record kind")
		}
		return installHistoryValue(m.Records, key, entry.Value)
	case 'o':
		return installHistoryValue(m.Operations, key, entry.Value)
	case 'a':
		return installHistoryValue(m.Attachments, key, entry.Value)
	case 'i':
		return installHistoryValue(m.PublishedInputs, key, entry.Value)
	case 's':
		return installHistoryValue(m.PublishedSources, key, entry.Value)
	case 'f':
		return installHistoryValue(m.CleanupFences, key, entry.Value)
	case 'g':
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != key {
			return errors.New("invalid history generation key")
		}
		if _, found := m.SealedGenerations[id]; found {
			return errors.New("duplicate history generation key")
		}
		reference, err := decodeHistoryValue[sealedReference](entry.Value)
		if err != nil {
			return err
		}
		if reference.Generation != id {
			return errors.New("history generation locator mismatch")
		}
		m.SealedGenerations[id] = reference
		return nil
	default:
		return errors.New("unknown history namespace")
	}
}

func historyLogicalValue(m catalogManifest, key string) any {
	id := key[2:]
	switch key[0] {
	case 'r':
		return m.Records[id]
	case 'o':
		return m.Operations[id]
	case 'a':
		return m.Attachments[id]
	case 'i':
		return m.PublishedInputs[id]
	case 's':
		return m.PublishedSources[id]
	case 'f':
		return m.CleanupFences[id]
	case 'g':
		if number, err := strconv.ParseInt(id, 10, 64); err == nil {
			return m.SealedGenerations[number]
		}
	}
	return nil // applyHistoryEntry already rejected every other namespace.
}
func (c *catalog) readHistoryPage(key string) (catalogHistoryPage, []byte, error) {
	var page catalogHistoryPage
	path, err := c.ownedPath(filepath.Join("catalog", key+".history"))
	var raw []byte
	if err == nil {
		raw, err = readJSON(path, &page)
	}
	if err != nil {
		if damagedJSON(raw, key, err) {
			err = &damagedObject{err}
		}
		return page, raw, fail(corruptPayload, "history page "+key, versionRef{}, err)
	}
	if digest(raw) != key {
		return page, raw, fail(corruptPayload, "history page "+key, versionRef{}, &damagedObject{errors.New("history page digest mismatch")})
	}
	if page.Format != catalogFormat {
		return page, raw, fail(unsupported, "history page "+key, versionRef{}, errors.New("unsupported history format"))
	}
	c.observeHistoryIO("verify")
	return page, raw, nil
}
func (c *catalog) loadCatalogHistory(m *catalogManifest, root string) (*catalogHistorySnapshot, error) {
	if m.Records == nil || m.Operations == nil || m.Attachments == nil || m.PublishedInputs == nil || m.PublishedSources == nil || m.SealedGenerations == nil || m.CleanupFences == nil {
		return nil, fail(corruptPayload, "history root", versionRef{}, errors.New("incomplete history maps"))
	}
	snapshot := &catalogHistorySnapshot{pages: map[string]bool{}, encoding: newHistoryEncoding()}
	var walk func(string, string, string, int) error
	walk = func(key, lower, upper string, depth int) error {
		if !validDigest(key) || snapshot.pages[key] || depth > 64 {
			return errors.New("invalid, repeated or too deep history page")
		}
		snapshot.pages[key] = true
		page, raw, err := c.readHistoryPage(key)
		if err != nil {
			return err
		}
		if (len(page.Entries) == 0) == (len(page.Children) == 0) || len(page.Children) > historyPageFanout {
			return errors.New("invalid history page shape")
		}
		previous := ""
		for i := range page.Entries {
			entry := &page.Entries[i]
			if err := prepareHistoryEntry(entry); err != nil {
				return err
			}
			hash := entry.hash
			if hash < lower || upper != "" && hash >= upper || previous != "" && hash < previous {
				return errors.New("history entry outside its indexed range")
			}
			previous = hash
			if err := applyHistoryEntry(m, *entry); err != nil {
				return err
			}
			snapshot.encoding.values[entry.Key] = catalogHistoryValue{value: historyLogicalValue(*m, entry.Key), entry: *entry}
		}
		prefix := lower[:depth]
		snapshot.encoding.chunks[prefix] = catalogHistoryChunk{page: page, raw: raw, key: key}
		for i, child := range page.Children {
			if !validDigest(child.First) || child.First < lower || upper != "" && child.First >= upper || i > 0 && page.Children[i-1].First >= child.First {
				return errors.New("invalid history child range")
			}
			end := upper
			if i+1 < len(page.Children) {
				end = page.Children[i+1].First
			}
			if err := walk(child.Digest, child.First, end, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root, "", "", 0); err != nil {
		return nil, fail(corruptPayload, "history root", versionRef{}, err)
	}
	return snapshot, nil
}
