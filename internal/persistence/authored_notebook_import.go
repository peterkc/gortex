package persistence

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
)

// ReadLegacyNotebookRecords prepares explicit storage-migrate sources. It does
// not open a database, publish a selection, rename a source or import at startup.
// Existing exports retain their revisions/tombstones. An identical composite
// identity is a no-op; conflicting content or revisions refuse the entire set.
func ReadLegacyNotebookRecords(repoRoots []string, existing []AuthoredRecord, parse func(id, contents string) (NotebookRow, error)) ([]AuthoredRecord, error) {
	records := make(map[authoredKey]AuthoredRecord)
	add := func(record AuthoredRecord) error {
		normalized, err := normalizeAuthoredRecord(record)
		if err != nil {
			return err
		}
		key := normalized.key()
		if previous, ok := records[key]; ok {
			if previous.Revision != normalized.Revision || previous.Tombstone != normalized.Tombstone || !bytes.Equal(previous.Data, normalized.Data) {
				return fmt.Errorf("notebook import identity %s/%s/%s: %w", key.kind, key.repo, key.id, ErrAuthoredConflict)
			}
			return nil
		}
		records[key] = normalized
		return nil
	}
	for _, record := range existing {
		if err := add(record); err != nil {
			return nil, err
		}
	}
	seen := make(map[string]bool)
	for _, source := range repoRoots {
		if source == "" {
			return nil, fmt.Errorf("notebook migration source root is empty: %w", ErrAuthoredInvalid)
		}
		root := pathkey.CanonicalPath(source)
		if seen[root] {
			continue
		}
		seen[root] = true
		imported, err := readLegacyNotebookRoot(root, parse)
		if err != nil {
			return nil, err
		}
		for _, record := range imported {
			if err := add(record); err != nil {
				return nil, err
			}
		}
	}
	return authoredSortedRecords(records), nil
}

func readLegacyNotebookRoot(repoRoot string, parse func(id, contents string) (NotebookRow, error)) ([]AuthoredRecord, error) {
	if parse == nil {
		return nil, fmt.Errorf("notebook migration parser is missing: %w", ErrAuthoredInvalid)
	}
	root, err := os.OpenRoot(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("notebook migration root %q: %w", repoRoot, err)
	}
	defer root.Close()
	const dir = ".gortex/notebook"
	notebook, err := root.Open(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("notebook migration directory: %w", err)
	}
	entries, readErr := notebook.ReadDir(-1)
	closeErr := notebook.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	var records []AuthoredRecord
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("notebook migration source %q is not regular: %w", entry.Name(), ErrAuthoredInvalid)
		}
		data, err := root.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		id := strings.TrimSuffix(entry.Name(), ".md")
		if id == "" {
			return nil, fmt.Errorf("notebook migration source has no ID: %w", ErrAuthoredInvalid)
		}
		row, err := parse(id, string(data))
		if err != nil {
			return nil, fmt.Errorf("notebook migration source %q: %w", entry.Name(), err)
		}
		encoded, err := json.Marshal(authoredNotebookRow(row))
		if err != nil {
			return nil, err
		}
		records = append(records, AuthoredRecord{Kind: AuthoredNotebooks, RepoKey: RepoCacheKey(repoRoot), ID: id, Revision: 1, Data: encoded})
	}
	return records, nil
}
