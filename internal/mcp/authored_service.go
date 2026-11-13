package mcp

import (
	"context"
	"errors"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/zzet/gortex/internal/persistence"
)

// ErrAuthoredRequiresDaemon refuses ownerless durable access, including reads.
var ErrAuthoredRequiresDaemon = errors.New("authored data requires the daemon; start it with `gortex daemon start --detach`")

// InitAuthored injects one daemon owner through the existing consumer seams.
// Former sidecar partitions and original record keys stay separate in Pebble.
// Binding performs no legacy import and never creates an implicit owner.
func (s *Server) InitAuthored(owner *persistence.AuthoredService, cacheDir, repoPath, notebookPath string) error {
	if s.authoredOwner != owner {
		s.scopesOnce = sync.Once{}
		s.scopes = nil
	}
	s.authoredOwner = owner
	if owner == nil {
		s.notes = nil
		s.memories = nil
		s.globalMemories = nil
		s.notebook = nil
		s.suppressions = nil
		s.promotedTools = nil
		return ErrAuthoredRequiresDaemon
	}
	return errors.Join(s.InitNotes(cacheDir, repoPath), s.InitMemories(cacheDir, repoPath), s.InitLearnedTools(cacheDir, repoPath), s.InitSuppressions(cacheDir, repoPath), s.InitNotebook(notebookPath))
}

// authoredRecords binds an existing owner; it never selects or opens a backend.
func (s *Server) authoredRecords(cacheDir, repoPath string) (*persistence.AuthoredSidecar, string, error) {
	if s == nil || s.authoredOwner == nil {
		return nil, "", ErrAuthoredRequiresDaemon
	}
	if cacheDir == "" || repoPath == "" {
		return nil, "", nil
	}
	return s.authoredOwner.Sidecar(persistence.DefaultSidecarPath(cacheDir)), persistence.RepoCacheKey(repoPath), nil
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
// service reopen. Ownerless servers refuse before any cache is read.
func (s *Server) ensureAuthoredAvailable() error {
	if s == nil || s.authoredOwner == nil {
		return ErrAuthoredRequiresDaemon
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
	if s == nil || s.authoredOwner == nil {
		return ErrAuthoredRequiresDaemon
	}
	if err := s.ensureAuthoredAvailable(); err != nil {
		return err
	}
	return s.ensureAuthoredScopes()
}

func (s *Server) ensureAuthoredScopes() error {
	st := s.scopeStoreOrInit()
	if st.sidecar == nil {
		return ErrAuthoredRequiresDaemon
	}
	// A lazy scope constructor can make this call's first open attempt. If
	// that failed, refuse now rather than making a second attempt in one call.
	if err := st.sidecar.(interface{ OpenError() error }).OpenError(); err != nil {
		return err
	}
	return st.recoverInitialLoad()
}
