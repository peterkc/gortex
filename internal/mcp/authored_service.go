package mcp

import (
	"os"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/review"
)

// InitAuthored injects one daemon owner through the existing consumer seams.
// Existing SQLite files/keys stay separate until the records/migration step.
// Unlike the legacy constructors, this binding performs no legacy import.
func (s *Server) InitAuthored(owner *persistence.AuthoredService, cacheDir, repoPath, notebookPath string) {
	s.authoredOwner = owner
	var records *persistence.AuthoredSidecar
	key := ""
	if cacheDir != "" && repoPath != "" {
		records = owner.Sidecar(persistence.DefaultSidecarPath(cacheDir))
		key = persistence.RepoCacheKey(repoPath)
	}
	if records == nil {
		s.notes = newNotesManagerFromRecords(nil, key)
		s.memories = newMemoryManagerFromRecords(nil, key)
		s.promotedTools = &promotedToolsManager{live: make(map[string]persistence.PromotedToolEntry)}
		s.suppressions = &suppressionManager{store: review.NewSuppressionStoreFromRecords(nil)}
	} else {
		s.notes = newNotesManagerFromRecords(records, key)
		s.memories = newMemoryManagerFromRecords(records, key)
		s.promotedTools = &promotedToolsManager{sidecar: records, repoKey: key, live: make(map[string]persistence.PromotedToolEntry)}
		s.suppressions = &suppressionManager{store: review.NewSuppressionStoreFromRecords(records), repoKey: key}
	}
	for _, name := range s.promotedTools.Load() {
		s.EnsureToolPromoted(name)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		global := owner.Sidecar(persistence.DefaultSidecarPath(platform.MemoriesDir()))
		s.globalMemories = newMemoryManagerFromRecords(global, persistence.RepoCacheKey("global"))
	}
	s.notebook = &notebookManager{}
	if notebookPath != "" {
		notebook := owner.Sidecar(persistence.DefaultSidecarPath(filepath.Join(notebookPath, ".gortex")))
		s.notebook = &notebookManager{sidecar: notebook, repoKey: persistence.RepoCacheKey(notebookPath), legacyDir: filepath.Join(notebookPath, ".gortex", "notebook"), ttl: 30 * 24 * time.Hour}
		// Preserve eager constructor opening without importing Markdown.
		_, _ = notebook.LoadNotebookRows(s.notebook.repoKey)
	}
}
