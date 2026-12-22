package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/query"
)

// Reach defaults to the session workspace. A singleton produced by a
// wildcard or an explicitly requested workspace is not a repository target.
func (s *Server) resolveRebuildScoped(ctx context.Context, leaf mcp.CallToolRequest, intent ToolIntent) (admittedSearchScope, error) {
	if s.hasRebuildSearchSelection != nil && !s.hasRebuildSearchSelection() {
		return admittedSearchScope{}, nil
	}
	repo := strings.TrimSpace(leaf.GetString("repo", ""))
	project := strings.TrimSpace(leaf.GetString("project", ""))
	ref := strings.TrimSpace(leaf.GetString("ref", ""))
	workspace := strings.TrimSpace(leaf.GetString("workspace", ""))
	scope := strings.TrimSpace(leaf.GetString("scope", ""))
	if repo == "*" || (workspace != "" && repo == "" && project == "" && ref == "" && scope == "") {
		return admittedSearchScope{}, nil
	}

	// Check named repo sets before the session ceiling can remove a member.
	var named map[string]bool
	var err error
	switch {
	case repo != "":
		if err := s.rebuildSearchRepoRefusal("", "repo:"+strings.Join(strings.Split(repo, ","), " repo:")); err != nil {
			return admittedSearchScope{}, err
		}
		if p := s.resolveRepoPrefix(repo); p != "" {
			named = map[string]bool{p: true}
		}
	case project != "" || ref != "":
		named, err = s.resolveRepoFilterArgs("", project, ref, false)
	case scope != "" && !gitDiffScopes[scope]:
		if saved, ok := s.lookupScope(scope); ok {
			named = s.scopeRepoSet(saved)
		}
	default:
		var bound bool
		named, bound = s.sessionWorkspaceRepoSet(ctx)
		if !bound || len(named) != 1 {
			return admittedSearchScope{}, nil
		}
	}
	if err != nil {
		return admittedSearchScope{}, err
	}
	for prefix := range named {
		root, err := s.selectedSearchRootForCWD(ctx, prefix)
		if err != nil {
			return admittedSearchScope{}, err
		}
		if root == "" {
			continue
		}
		if len(named) != 1 {
			return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: rebuildMixedRepositories, message: "request names selected and Native repositories"}
		}
		resolved, err := s.resolveScopeForRequest(ctx, leaf, intent)
		if err != nil || (resolved.RepoAllow != nil && !resolved.RepoAllow[prefix]) {
			return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: ErrorCode(graphview.CodeSelectorConflict), message: "request selectors do not admit the selected repository"}
		}
		return admittedSearchScope{resolved: resolved, root: root, prefix: prefix}, nil
	}
	return admittedSearchScope{}, nil
}

// The store's lease uses its own owner and slugs, not the Native request's
// wire attribution. Only translate the checked scope, never widen it.
func (r *rebuildRead) storedReadScope(opts query.QueryOptions) query.QueryOptions {
	if !r.selectedSearch() {
		return opts
	}
	pin := r.checkout
	native := RebuildSnapshotPin{RepoPrefix: pin.searchPrefix, WorkspaceID: pin.searchWorkspace, ProjectID: pin.searchProject}
	if rebuildFileScopeAllows(opts, native) {
		opts.RepoAllow = map[string]bool{pin.RepoPrefix: true}
		opts.WorkspaceID, opts.ProjectID = pin.WorkspaceID, pin.ProjectID
	}
	return opts
}

func (s *Server) rebuildAdmittedScope(ctx context.Context, req mcp.CallToolRequest, intent ToolIntent) (ResolvedScope, *mcp.CallToolResult) {
	if admitted, ok := ctx.Value(admittedSearchScopeKey{}).(admittedSearchScope); ok && admitted.root != "" {
		return admitted.resolved, nil
	}
	return s.resolveScope(ctx, req, intent)
}

func (r *rebuildRead) relationTargetIDs(target string) []string {
	if r.selectedSearch() {
		target = r.searchStoredID(target)
	}
	return r.symbolIDs(target)
}

// Project response copies after the traversal has finished with stored keys.
func (s *Server) projectRebuildSubGraph(read *rebuildRead, sg *query.SubGraph) error {
	if !read.selectedSearch() {
		return nil
	}
	ids := make(map[string]string, len(sg.Nodes))
	for i, node := range sg.Nodes {
		row := s.projectSearchRow(read, node)
		ids[node.ID] = row.ID
		sg.Nodes[i] = row
	}
	for i, edge := range sg.Edges {
		row := *edge
		if id, ok := ids[edge.From]; ok {
			row.From = id
		}
		if id, ok := ids[edge.To]; ok {
			row.To = id
		}
		if edge.FilePath != "" {
			row.FilePath = read.checkout.searchPrefix + "/" + edge.FilePath
		}
		sg.Edges[i] = &row
	}
	for id, note := range sg.CallerNotes {
		if projected, ok := ids[id]; ok && projected != id {
			if _, exists := sg.CallerNotes[projected]; exists {
				return fmt.Errorf("selected caller note ID %q is ambiguous", projected)
			}
			delete(sg.CallerNotes, id)
			sg.CallerNotes[projected] = note
		}
	}
	return nil
}
