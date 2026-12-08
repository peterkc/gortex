package mcp

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/query"
)

func (s *Server) handleRebuildFileSummary(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead, path string) (*mcp.CallToolResult, error) {
	file, ok := rebuildSummaryPath(read.checkout, path)
	if !ok {
		return fileNotIndexedGuidance(path, fileNotIndexedState{}), nil
	}
	allowed, err := s.resolveRepoFilter(ctx, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	session, bound := s.sessionScopeOptions(ctx)
	if !read.allowsScopes(query.QueryOptions{RepoAllow: allowed}, session, bound) {
		return fileNotIndexedGuidance(file, fileNotIndexedState{Indexed: true, OutOfScope: true}), nil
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
	return s.returnFileSummary(ctx, req, sg, dependents, rebuildSummaryETag(ctx), "")
}

// Convert only relative-to-lease spelling; do not ask a live index or source
// resolver to decide which file owns this pinned request.
func rebuildSummaryPath(pin RebuildSnapshotPin, name string) (string, bool) {
	if filepath.IsAbs(name) {
		if !filepath.IsAbs(pin.CheckoutRoot) {
			return "", false
		}
		rel, err := filepath.Rel(pin.CheckoutRoot, name)
		if err != nil {
			return "", false
		}
		name = rel
	}
	if !filepath.IsLocal(name) || strings.ContainsAny(name, "\\\x00") {
		return "", false
	}
	key := graphPathKey(filepath.Clean(name))
	if key == "." {
		return "", false
	}
	if prefix := pin.RepoPrefix; prefix != "" && !strings.HasPrefix(key, prefix+"/") {
		key = prefix + "/" + key
	}
	return key, true
}
