package mcp

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/persistence"
)

// ReadLegacyNotebookRecords is a source-only adapter for storage migrate.
// Constructors, reports and daemon startup must never call it.
func ReadLegacyNotebookRecords(repoRoots []string, existing []persistence.AuthoredRecord) ([]persistence.AuthoredRecord, error) {
	return persistence.ReadLegacyNotebookRecords(repoRoots, existing, parseNotebookMigration)
}

func parseNotebookMigration(id, contents string) (persistence.NotebookRow, error) {
	if match := notebookFrontmatterRe.FindStringSubmatch(contents); match != nil {
		for _, line := range strings.Split(match[1], "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			key, value, ok := strings.Cut(line, ":")
			if !ok {
				return persistence.NotebookRow{}, fmt.Errorf("invalid notebook frontmatter: %w", persistence.ErrAuthoredInvalid)
			}
			key, value = strings.TrimSpace(key), strings.TrimSpace(value)
			switch key {
			case "id":
				if yamlUnescapeOneLine(value) != id {
					return persistence.NotebookRow{}, fmt.Errorf("notebook ID differs from filename: %w", persistence.ErrAuthoredConflict)
				}
			case "title", "tags", "symbol_ids":
			case "created", "updated", "last_used":
				if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
					return persistence.NotebookRow{}, fmt.Errorf("notebook %s: %w", key, err)
				}
			case "used_count":
				if _, err := strconv.ParseUint(value, 10, 64); err != nil {
					return persistence.NotebookRow{}, fmt.Errorf("notebook used_count: %w", err)
				}
			default:
				return persistence.NotebookRow{}, fmt.Errorf("unsupported notebook field %q: %w", key, persistence.ErrAuthoredInvalid)
			}
		}
	}
	row, _ := importLegacyNotebookMD(id, contents)
	return row, nil
}
