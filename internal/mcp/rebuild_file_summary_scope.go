package mcp

import (
	"context"
	"path/filepath"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
)

func (s *Server) resolveRebuildSummary(ctx context.Context, leaf mcp.CallToolRequest) (admittedSearchScope, error) {
	if s.hasRebuildSearchSelection != nil && !s.hasRebuildSearchSelection() {
		return admittedSearchScope{}, nil
	}
	path := leaf.GetString("path", "")
	if path == "" {
		return admittedSearchScope{}, nil
	}
	abs, _, err := s.resolveFilePath(ctx, path)
	if err != nil {
		if s.selectedSearchRoot(s.resolveRepoPrefix(path)) != "" || s.selectedSearchRoot(matchedRepoPrefix(s.multiIndexer, path)) != "" {
			return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: ErrorCode(graphview.CodeSelectorConflict), message: err.Error()}
		}
		return admittedSearchScope{}, nil // Native owns other path misses.
	}
	prefix := s.resolveRepoPrefix(abs)
	root := s.selectedSearchRoot(prefix)
	if root == "" {
		return admittedSearchScope{}, nil
	}
	physical := pathkey.CanonicalPath(abs)
	checkout, found, err := s.registeredCheckoutForPath(ctx, physical)
	if err != nil {
		return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: "read_error", message: err.Error()}
	}
	if !found || !pathkey.EqualPaths(pathkey.CanonicalExistingRoot(checkout.RootPath), root) || checkoutControlRootOwnsPath(root, physical) != nil {
		return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: ErrorCode(graphview.CodeSelectorConflict), message: "file does not belong to the selected checkout"}
	}
	resolved, err := s.resolveScopeForRequest(ctx, leaf, IntentReach)
	if err != nil || (resolved.RepoAllow != nil && !resolved.RepoAllow[prefix]) || s.repoPrefixInSessionScope(ctx, prefix, path) != nil {
		return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: ErrorCode(graphview.CodeSelectorConflict), message: "file target conflicts with the active repository scope"}
	}
	return admittedSearchScope{resolved: resolved, root: root, prefix: prefix, file: filepath.Clean(physical)}, nil
}
