package mcp

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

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
		_, s.notebook.loadErr = notebook.LoadNotebookRows(s.notebook.repoKey)
	}
}

// wrapAuthoredAvailability runs before facade capture, so both the legacy and
// compact surfaces use the same daemon refusal/recovery boundary. Construction
// happens before InitAuthored; the owner check must therefore be at call time.
func (s *Server) wrapAuthoredAvailability(name string, handler server.ToolHandlerFunc) server.ToolHandlerFunc {
	switch name {
	case "save_note", "query_notes", "distill_session",
		"store_memory", "query_memories", "surface_memories", "check_onboarding_performed", "edit_memory", "rename_memory",
		"notebook_save", "notebook_find", "notebook_list", "notebook_show", "notebook_used",
		"save_scope", "list_scopes", "delete_scope", "suppress_finding", "replay_episode", "why":
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var err error
			if name == "save_scope" || name == "list_scopes" || name == "delete_scope" {
				err = s.ensureAuthoredScopeAvailable()
			} else {
				err = s.ensureAuthoredAvailable()
			}
			if err != nil {
				return mcp.NewToolResultError("authored storage unavailable: " + err.Error()), nil
			}
			return handler(ctx, req)
		}
	default:
		return handler
	}
}

// ensureAuthoredAvailable never reloads healthy caches. Only a failed initial
// load is rebuilt, under that manager's existing lock, after one serialized
// service reopen. Legacy/embedded servers deliberately keep their old policy.
func (s *Server) ensureAuthoredAvailable() error {
	if s.authoredOwner == nil {
		return nil
	}
	if err := s.authoredOwner.EnsureAvailable(); err != nil {
		return err
	}
	if err := s.notes.recoverInitialLoad(); err != nil {
		return err
	}
	if err := s.memories.recoverInitialLoad(); err != nil {
		return err
	}
	if err := s.globalMemories.recoverInitialLoad(); err != nil {
		return err
	}
	if s.notebook != nil {
		s.notebook.mu.Lock()
		if s.notebook.loadErr != nil {
			_, s.notebook.loadErr = s.notebook.sidecar.LoadNotebookRows(s.notebook.repoKey)
		}
		err := s.notebook.loadErr
		s.notebook.mu.Unlock()
		return err
	}
	return nil
}

// ensureAuthoredScopeAvailable also serves graph requests that explicitly
// select a saved scope. They need authored data; ordinary graph calls do not.
func (s *Server) ensureAuthoredScopeAvailable() error {
	if s.authoredOwner == nil {
		return nil
	}
	if err := s.ensureAuthoredAvailable(); err != nil {
		return err
	}
	return s.ensureAuthoredScopes()
}

func (s *Server) ensureAuthoredScopes() error {
	st := s.scopeStoreOrInit()
	// A lazy scope constructor can make this call's first open attempt. If
	// that failed, refuse now rather than making a second attempt in one call.
	if err := st.sidecar.(interface{ OpenError() error }).OpenError(); err != nil {
		return err
	}
	return st.recoverInitialLoad()
}
