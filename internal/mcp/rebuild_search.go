package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// RebuildSearchOpener checks the route for an authorized canonical checkout.
// Only a zero pin with no error means that checkout is not selected.
type RebuildSearchOpener func(context.Context, string) (RebuildSnapshotPin, error)

type admittedSearchScopeKey struct{}

type admittedSearchScope struct {
	resolved     ResolvedScope
	root, prefix string
}

func (s *Server) resolveRebuildSearch(ctx context.Context, leaf mcp.CallToolRequest) (admittedSearchScope, error) {
	q := leaf.GetString("query", "")
	fq := parseFieldQuery(q)
	if err := s.validateRebuildSearchSelectors(leaf, q); err != nil {
		if s.searchTouchesRebuild(ctx, leaf, q) {
			return admittedSearchScope{}, err
		}
		return admittedSearchScope{}, nil
	}
	resolved, err := s.resolveScopeForRequest(ctx, requestWithInlineScopeClauses(leaf, fq), IntentLocate)
	if err != nil {
		// The Native resolver owns ordinary scope errors.
		return admittedSearchScope{}, nil
	}
	prefix := rebuildSearchRepo(resolved, leaf.GetString("repo", ""), fq.Repo)
	root := s.selectedSearchRootForCWD(ctx, prefix)
	if root == "" {
		return admittedSearchScope{}, nil
	}
	return admittedSearchScope{resolved: resolved, root: root, prefix: prefix}, nil
}

// Explicitly broad requests stay Native even if the scope resolves to one repo.
func rebuildSearchRepo(resolved ResolvedScope, repoArg, inlineRepo string) string {
	repo := strings.TrimSpace(repoArg)
	if repo == "" {
		repo = inlineRepo
	}
	prefix, repoScope := strings.CutPrefix(resolved.Applied, "repo:")
	if repo == "*" || !repoScope || len(resolved.RepoAllow) != 1 || !resolved.RepoAllow[prefix] {
		return ""
	}
	return prefix
}

func (s *Server) selectedSearchRoot(prefix string) string {
	if prefix != "" && s.multiIndexer != nil && s.isRebuildSearchSelected != nil {
		if meta := s.multiIndexer.GetMetadata(prefix); meta != nil {
			root := pathkey.CanonicalExistingRoot(meta.RootPath)
			if s.isRebuildSearchSelected(root) {
				return root
			}
		}
	}
	return ""
}

// A home repository does not select the route unless the CWD is in its
// registered primary checkout, not a worktree or a containing directory.
func (s *Server) selectedSearchRootForCWD(ctx context.Context, prefix string) string {
	root := s.selectedSearchRoot(prefix)
	if root != "" {
		checkout, found, err := s.checkoutForRequestPath(ctx, SessionCWDFromContext(ctx))
		if err == nil && found && pathkey.EqualPaths(pathkey.CanonicalExistingRoot(checkout.RootPath), root) {
			return root
		}
	}
	return ""
}

// Check raw selectors independently: an early validation error must not hide
// a selected checkout named later in the query or in a different selector.
func (s *Server) searchTouchesRebuild(ctx context.Context, leaf mcp.CallToolRequest, q string) bool {
	selectedRepo := func(repo string) bool { return s.selectedSearchRoot(s.resolveRepoPrefix(repo)) != "" }
	selectedSet := func(repos map[string]bool) bool {
		for prefix := range repos {
			if s.selectedSearchRoot(prefix) != "" {
				return true
			}
		}
		return false
	}
	selectedProject := func(project string) bool {
		allowed, _ := s.resolveRepoFilterArgs("", strings.TrimSpace(project), "", false)
		return selectedSet(allowed)
	}
	home, _ := s.sessionLocality(ctx)
	if s.selectedSearchRootForCWD(ctx, home) != "" || selectedRepo(strings.TrimSpace(leaf.GetString("repo", ""))) || selectedProject(leaf.GetString("project", "")) {
		return true
	}
	for _, tok := range strings.Fields(q) {
		key, val, _ := strings.Cut(tok, ":")
		if val != "" && (strings.EqualFold(key, "repo") && selectedRepo(val) || strings.EqualFold(key, "project") && selectedProject(val)) {
			return true
		}
	}
	if ref := strings.TrimSpace(leaf.GetString("ref", "")); ref != "" {
		allowed, _ := s.resolveRepoFilterArgs("", "", ref, false)
		if selectedSet(allowed) {
			return true
		}
	}
	if named := strings.TrimSpace(leaf.GetString("scope", "")); named != "" && !gitDiffScopes[named] {
		if scope, ok := s.lookupScope(named); ok {
			return selectedSet(s.scopeRepoSet(scope))
		}
	}
	return false
}

func (s *Server) validateRebuildSearchSelectors(leaf mcp.CallToolRequest, q string) error {
	// Inline clauses are last-wins in ordinary field parsing. Check every
	// selector before merging it with the explicit argument or clamping it.
	repo, project := strings.TrimSpace(leaf.GetString("repo", "")), strings.TrimSpace(leaf.GetString("project", ""))
	normalizeRepo := func(value string) string {
		if value == "" || value == "*" {
			return value
		}
		return s.resolveRepoPrefix(value)
	}
	repoPrefix := normalizeRepo(repo)
	if repo != "" && repoPrefix == "" {
		return fmt.Errorf("unknown repository %q", repo)
	}
	for _, tok := range strings.Fields(q) {
		key, val, ok := strings.Cut(tok, ":")
		if !ok || val == "" {
			continue
		}
		switch strings.ToLower(key) {
		case "repo":
			prefix := normalizeRepo(val)
			if prefix == "" {
				return fmt.Errorf("unknown repository %q", val)
			}
			if repoPrefix != "" && prefix != repoPrefix {
				return fmt.Errorf("search names conflicting repositories")
			}
			repoPrefix = prefix
		case "project":
			if project != "" && val != project {
				return fmt.Errorf("search names conflicting projects")
			}
			project = val
		}
	}
	ref := strings.TrimSpace(leaf.GetString("ref", ""))
	named := strings.TrimSpace(leaf.GetString("scope", ""))
	if named != "" && !gitDiffScopes[named] && (repoPrefix != "" || project != "" || ref != "") {
		return fmt.Errorf("saved search scope cannot be combined with repo, project or ref")
	}
	if repoPrefix != "" && (project != "" || ref != "") {
		// The ordinary resolver short-circuits on a repo argument. Check
		// the other raw selectors before it can narrow them away.
		allowed, err := s.resolveRepoFilterArgs("", project, ref, false)
		if err != nil {
			return err
		}
		if repoPrefix != "*" && !allowed[repoPrefix] {
			return fmt.Errorf("repo, project and ref do not select the same checkout")
		}
	}
	return nil
}

func (s *Server) resolveSearchScope(ctx context.Context, leaf mcp.CallToolRequest, fq fieldQuery) (ResolvedScope, *mcp.CallToolResult) {
	if scope, ok := ctx.Value(admittedSearchScopeKey{}).(admittedSearchScope); ok && scope.root != "" {
		return scope.resolved, nil
	}
	return s.resolveScope(ctx, requestWithInlineScopeClauses(leaf, fq), IntentLocate)
}

// searchRowPrefix is the Native wire prefix for a row owned by the leased checkout.
func (r *rebuildRead) searchRowPrefix(row *graph.Node) string {
	if r == nil || row.RepoPrefix != r.checkout.RepoPrefix {
		return ""
	}
	// Global synthetic attribution buckets are not emitted through
	// Indexer.applyRepoPrefix. A pathless source row still gets a prefix.
	if row.FilePath != "" && !graph.IsAuditableRepoSourcePath(repoRelativePath(row)) {
		return ""
	}
	return r.checkout.searchPrefix
}

// Apply Native spelling only to response copies, after owner authorization.
// Absolute attribution was computed in the leased (unprefixed) namespace.
func (s *Server) projectSearchRows(ctx context.Context, nodes []*graph.Node) []*graph.Node {
	rows := s.withAbsPaths(ctx, nodes)
	read := rebuildReadFromContext(ctx)
	if read == nil || read.checkout.searchPrefix == "" {
		return rows
	}
	for _, row := range rows {
		if row == nil {
			continue
		}
		if prefix := read.searchRowPrefix(row); prefix != "" {
			row.ID = prefix + "/" + row.ID
			row.FilePath = prefix + "/" + row.FilePath
			row.RepoPrefix = prefix
			row.WorkspaceID = read.checkout.searchWorkspace
			row.ProjectID = read.checkout.searchProject
		} else if row.RepoPrefix == "" && s.multiIndexer != nil {
			// Native resolves unowned attribution against a sole tracked repo.
			// Synthetic buckets are not files; no worktree stat is needed.
			row.AbsoluteFilePath = ""
			if root, ok := s.multiIndexer.RepoRoot(""); ok {
				row.AbsoluteFilePath = filepath.Join(root, filepath.FromSlash(row.FilePath))
			}
		}
	}
	return rows
}
