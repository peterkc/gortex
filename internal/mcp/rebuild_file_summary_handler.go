package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/query"
)

func (s *Server) handleRebuildFileSummary(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead, path string) (*mcp.CallToolResult, error) {
	selected, _ := ctx.Value(admittedSearchScopeKey{}).(admittedSearchScope)
	if selected.file != "" {
		path = selected.file
	}
	file, ok := rebuildSummaryPath(read.checkout, path)
	if !ok {
		return fileNotIndexedGuidance(path, fileNotIndexedState{}), nil
	}
	opts := queryOptionsForResolvedScope(selected.resolved)
	if selected.file == "" {
		allowed, err := s.resolveRepoFilter(ctx, req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		opts = query.QueryOptions{RepoAllow: allowed}
	}
	session, bound := s.sessionScopeOptions(ctx)
	if !read.allowsScopes(read.storedReadScope(opts), read.storedReadScope(session), bound) {
		return newRecoverableResult(RecoverableGuidance{
			Condition:      ErrCodeFileNotIndexed,
			Message:        fmt.Sprintf("cannot check %q with the current repo/project/ref scope. Check the request filter or change the active scope.", file),
			SuggestedTools: []string{"set_active_project"},
			Data:           map[string]any{"path": file, "out_of_scope": true},
		}), nil
	}
	if err := requireRebuildCountCoverage(ctx, read); err != nil {
		return nil, err
	}
	compact := isCompact(req)
	countsOnly := s.isGCX(ctx, req) && !compact
	sg, dependents, err := rebuildFileSummaryContext(ctx, read, file, countsOnly, !countsOnly && !compact)
	if err != nil {
		return nil, err
	}
	if len(sg.Nodes) == 0 {
		return fileNotIndexedGuidance(file, fileNotIndexedState{}), nil
	}
	sg = stripNonDefinitionNodes(sg)
	if len(sg.Nodes) == 0 {
		return fileNotIndexedGuidance(file, fileNotIndexedState{Indexed: true}), nil
	}
	if err := s.projectRebuildSubGraph(read, sg); err != nil {
		return nil, err
	}
	if read.selectedSearch() {
		for i, path := range dependents {
			dependents[i] = read.checkout.searchPrefix + "/" + path
		}
	}
	return s.returnFileSummary(ctx, req, sg, dependents, rebuildSummaryETag(ctx), "")
}

// Use only lexical paths in the selected lease, never the live path resolver.
func rebuildSummaryPath(pin RebuildSnapshotPin, name string) (string, bool) {
	if strings.ContainsRune(name, '\x00') {
		return "", false
	}
	absolute := filepath.IsAbs(name)
	if absolute {
		if !filepath.IsAbs(pin.CheckoutRoot) {
			return "", false
		}
		rel, err := filepath.Rel(pin.CheckoutRoot, name)
		if err != nil {
			return "", false
		}
		name = rel
	}
	name = graphPathKey(name)
	if !filepath.IsLocal(name) || strings.ContainsRune(name, '\\') {
		return "", false
	}

	prefix := pin.RepoPrefix
	if !absolute && prefix != "" {
		// Check containment after the explicit owner prefix, before Clean
		// can turn a prefix-relative escape into an ordinary bare path.
		spelling := name
		for strings.HasPrefix(spelling, "./") {
			spelling = strings.TrimLeft(spelling[2:], "/")
		}
		if suffix, ok := strings.CutPrefix(spelling, prefix+"/"); ok {
			suffix = strings.TrimLeft(suffix, "/")
			if !filepath.IsLocal(suffix) || filepath.Clean(suffix) == "." {
				return "", false
			}
		}
	}
	key := graphPathKey(filepath.Clean(name))
	if key == "." {
		return "", false
	}
	// An absolute path's relative suffix is never a stored owner prefix.
	if prefix != "" && (absolute || !strings.HasPrefix(key, prefix+"/")) {
		key = prefix + "/" + key
	}
	return key, true
}
