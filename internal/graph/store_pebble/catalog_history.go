package store_pebble

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
)

// The logical catalog remains the existing typed map set. Its disk root moves
// lifetime histories into digest-addressed leaves and a bounded 64-way index.
// A large individual entry retains the ordinary per-object catalog size cap.
const historyPageBytes = 16 << 10
const historyPageFanout = 64

type catalogHistoryEntry struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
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

func historyRecordKey(key string) bool {
	return strings.HasPrefix(key, nativeCatalogPrefix+"ref-build/") || strings.HasPrefix(key, nativeCatalogPrefix+"ref-token/")
}

func marshalCatalogHistory(m catalogManifest) ([]byte, map[string][]byte, error) {
	wire := cloneManifest(m)
	entries := make([]catalogHistoryEntry, 0)
	add := func(key string, value any) error {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		entries = append(entries, catalogHistoryEntry{Key: key, Value: raw})
		return nil
	}
	for key, row := range m.Records {
		if historyRecordKey(key) {
			if err := add("r:"+key, row); err != nil {
				return nil, nil, err
			}
			delete(wire.Records, key)
		}
	}
	for key, value := range m.Operations {
		if err := add("o:"+key, value); err != nil {
			return nil, nil, err
		}
	}
	for key, value := range m.Attachments {
		if err := add("a:"+key, attachmentReference(value)); err != nil {
			return nil, nil, err
		}
	}
	for key, value := range m.PublishedInputs {
		if err := add("i:"+key, value); err != nil {
			return nil, nil, err
		}
	}
	for key, value := range m.PublishedSources {
		if err := add("s:"+key, value); err != nil {
			return nil, nil, err
		}
	}
	clear(wire.Operations)
	clear(wire.Attachments)
	clear(wire.PublishedInputs)
	clear(wire.PublishedSources)
	root, objects, err := packCatalogHistory(entries)
	if err != nil {
		return nil, nil, err
	}
	wire.HistoryRoot = root
	raw, err := json.Marshal(wire)
	return raw, objects, err
}

func packCatalogHistory(entries []catalogHistoryEntry) (string, map[string][]byte, error) {
	hashes := make(map[string]string, len(entries))
	for _, entry := range entries {
		hashes[entry.Key] = digest([]byte(entry.Key))
	}
	slices.SortFunc(entries, func(a, b catalogHistoryEntry) int {
		if n := cmp.Compare(hashes[a.Key], hashes[b.Key]); n != 0 {
			return n
		}
		return cmp.Compare(a.Key, b.Key)
	})
	objects := make(map[string][]byte)
	put := func(page catalogHistoryPage, first string) (catalogHistoryChild, error) {
		raw, err := json.Marshal(page)
		if err != nil {
			return catalogHistoryChild{}, err
		}
		key := digest(raw)
		objects[key] = raw
		return catalogHistoryChild{First: first, Digest: key}, nil
	}
	var level []catalogHistoryChild
	for start := 0; start < len(entries); {
		end, size := start, 64
		for end < len(entries) {
			raw, err := json.Marshal(entries[end])
			if err != nil {
				return "", nil, err
			}
			if end > start && size+len(raw)+1 > historyPageBytes && hashes[entries[end-1].Key] != hashes[entries[end].Key] {
				break
			}
			size += len(raw) + 1
			end++
		}
		child, err := put(catalogHistoryPage{Format: catalogFormat, Entries: entries[start:end]}, hashes[entries[start].Key])
		if err != nil {
			return "", nil, err
		}
		level = append(level, child)
		start = end
	}
	for len(level) > 1 {
		var next []catalogHistoryChild
		for start := 0; start < len(level); start += historyPageFanout {
			end := min(start+historyPageFanout, len(level))
			if end-start == 1 {
				next = append(next, level[start])
				continue
			}
			child, err := put(catalogHistoryPage{Format: catalogFormat, Children: level[start:end]}, level[start].First)
			if err != nil {
				return "", nil, err
			}
			next = append(next, child)
		}
		level = next
	}
	if len(level) == 0 {
		return "", objects, nil
	}
	return level[0].Digest, objects, nil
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
	default:
		return errors.New("unknown history namespace")
	}
}

func (c *catalog) readHistoryPage(key string) (catalogHistoryPage, error) {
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
		return page, fail(corruptPayload, "history page "+key, versionRef{}, err)
	}
	if digest(raw) != key {
		return page, fail(corruptPayload, "history page "+key, versionRef{}, &damagedObject{errors.New("history page digest mismatch")})
	}
	if page.Format != catalogFormat {
		return page, fail(unsupported, "history page "+key, versionRef{}, errors.New("unsupported history format"))
	}
	return page, nil
}

func (c *catalog) loadCatalogHistory(m *catalogManifest, root string) error {
	if m.Records == nil || m.Operations == nil || m.Attachments == nil || m.PublishedInputs == nil || m.PublishedSources == nil {
		return fail(corruptPayload, "history root", versionRef{}, errors.New("incomplete history maps"))
	}
	seen := map[string]bool{}
	var walk func(string, string, string, int) error
	walk = func(key, lower, upper string, depth int) error {
		if !validDigest(key) || seen[key] || depth > 64 {
			return errors.New("invalid, repeated or too deep history page")
		}
		seen[key] = true
		page, err := c.readHistoryPage(key)
		if err != nil {
			return err
		}
		if (len(page.Entries) == 0) == (len(page.Children) == 0) || len(page.Children) > historyPageFanout {
			return errors.New("invalid history page shape")
		}
		previous := ""
		for _, entry := range page.Entries {
			hash := digest([]byte(entry.Key))
			if hash < lower || upper != "" && hash >= upper || previous != "" && hash < previous {
				return errors.New("history entry outside its indexed range")
			}
			previous = hash
			if err := applyHistoryEntry(m, entry); err != nil {
				return err
			}
		}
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
		return fail(corruptPayload, "history root", versionRef{}, err)
	}
	return nil
}
