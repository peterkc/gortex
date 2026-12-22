package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
)

// RebuildSearchOpener checks the route for an authorized canonical checkout.
// Only a zero pin with no error means that checkout is not selected.
type RebuildSearchOpener func(context.Context, string) (RebuildSnapshotPin, error)

const rebuildMixedRepositories ErrorCode = "mixed_repositories"

type rebuildSearchScopeRefusal struct {
	code    ErrorCode
	message string
}

func (e *rebuildSearchScopeRefusal) Error() string { return e.message }

type admittedSearchScopeKey struct{}

type admittedSearchScope struct {
	resolved     ResolvedScope
	root, prefix string
	file         string
}

func (s *Server) resolveRebuildSearch(ctx context.Context, leaf mcp.CallToolRequest) (admittedSearchScope, error) {
	if s.hasRebuildSearchSelection != nil && !s.hasRebuildSearchSelection() {
		return admittedSearchScope{}, nil
	}
	q := leaf.GetString("query", "")
	fq := parseFieldQuery(q)
	if err := s.validateRebuildSearchSelectors(ctx, leaf, q); err != nil {
		if repoErr := s.rebuildSearchRepoRefusal(leaf.GetString("repo", ""), q); repoErr != nil {
			return admittedSearchScope{}, repoErr
		}
		var refusal *rebuildSearchScopeRefusal
		if errors.As(err, &refusal) || s.searchTouchesRebuild(ctx, leaf, q) {
			return admittedSearchScope{}, err
		}
		return admittedSearchScope{}, nil
	}
	explicitRepo := strings.TrimSpace(leaf.GetString("repo", ""))
	if explicitRepo == "" {
		explicitRepo = fq.Repo
	}
	if explicitRepo != "" && explicitRepo != "*" {
		prefix := s.resolveRepoPrefix(explicitRepo)
		if root := s.selectedSearchRoot(prefix); root != "" {
			cwd := SessionCWDFromContext(ctx)
			checkout, found, lookupErr := s.checkoutForRequestPath(ctx, cwd)
			var cwdPrefix string
			if lookupErr == nil && found {
				if !pathkey.EqualPaths(pathkey.CanonicalExistingRoot(checkout.RootPath), root) {
					// Linked checkouts of this repository still use their Native view.
					cwdPrefix = s.repoPrefixForCheckout(ctx, checkout)
				}
			} else if cwd != "" {
				candidate := s.multiIndexer.RepoForFile(cwd)
				// Containment alone cannot bind an unregistered nested checkout.
				if meta := s.multiIndexer.GetMetadata(candidate); meta != nil && checkoutControlRootOwnsPath(meta.RootPath, cwd) == nil {
					if lookupErr != nil {
						return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: "read_error", message: lookupErr.Error()}
					}
					cwdPrefix = candidate
				}
			}
			if cwdPrefix != "" && cwdPrefix != prefix {
				return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: ErrorCode(graphview.CodeSelectorConflict), message: "repository selector conflicts with the canonical checkout for the session"}
			}
		}
	}
	resolved, err := s.resolveScopeForRequest(ctx, requestWithInlineScopeClauses(leaf, fq), IntentLocate)
	if err != nil {
		// The Native resolver owns ordinary scope errors.
		return admittedSearchScope{}, nil
	}
	prefix := rebuildSearchRepo(resolved, leaf.GetString("repo", ""), fq.Repo)
	root, err := s.selectedSearchRootForCWD(ctx, prefix)
	if err != nil {
		return admittedSearchScope{}, err
	}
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

// Search can select or refuse for a repo only from its registered primary
// checkout, not a worktree, a neighbor, or a containing directory.
func (s *Server) selectedSearchRoot(prefix string) string {
	if prefix == "" || s.multiIndexer == nil || s.isRebuildSearchSelected == nil {
		return ""
	}
	meta := s.multiIndexer.GetMetadata(prefix)
	if meta == nil {
		return ""
	}
	root := pathkey.CanonicalExistingRoot(meta.RootPath)
	if !s.isRebuildSearchSelected(root) {
		return ""
	}
	return root
}

func (s *Server) selectedSearchRootForCWD(ctx context.Context, prefix string) (string, error) {
	root := s.selectedSearchRoot(prefix)
	if root == "" {
		return "", nil
	}
	cwd := SessionCWDFromContext(ctx)
	checkout, found, err := s.checkoutForRequestPath(ctx, cwd)
	if err != nil && cwd != "" && checkoutControlRootOwnsPath(root, cwd) == nil {
		return "", &rebuildSearchScopeRefusal{code: "read_error", message: err.Error()}
	}
	if err != nil || !found || !pathkey.EqualPaths(pathkey.CanonicalExistingRoot(checkout.RootPath), root) {
		return "", nil
	}
	return root, nil
}

// Revisit the raw repo selectors on validation failure. A conflict or bad
// name early in the request must not hide a selected repo named later.
func (s *Server) rebuildSearchRepoRefusal(repo, query string) error {
	var first, unknown string
	var selected, mixed bool
	visit := func(value string) {
		if value == "" {
			return
		}
		prefix := value
		if value != "*" {
			prefix = s.resolveRepoPrefix(value)
			if prefix == "" {
				if unknown == "" {
					unknown = value
				}
				return
			}
		}
		selected = selected || s.selectedSearchRoot(prefix) != ""
		if first == "" {
			first = prefix
		} else {
			mixed = mixed || first != prefix
		}
	}
	visit(strings.TrimSpace(repo))
	for _, tok := range strings.Fields(query) {
		if key, val, ok := strings.Cut(tok, ":"); ok && strings.EqualFold(key, "repo") {
			visit(val)
		}
	}
	if selected && unknown != "" {
		return fmt.Errorf("unknown repository %q", unknown)
	}
	if selected && mixed {
		return &rebuildSearchScopeRefusal{code: rebuildMixedRepositories, message: "search names conflicting repositories"}
	}
	return nil
}

// Check raw selectors independently: an early validation error must not hide
// a selected checkout named later in the query or in a different selector.
func (s *Server) searchTouchesRebuild(ctx context.Context, leaf mcp.CallToolRequest, q string) bool {
	selected := func(prefix string) bool {
		root, err := s.selectedSearchRootForCWD(ctx, prefix)
		return root != "" || err != nil
	}
	selectedRepo := func(repo string) bool { return selected(s.resolveRepoPrefix(repo)) }
	selectedSet := func(repos map[string]bool) bool {
		for prefix := range repos {
			if selected(prefix) {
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
	if selected(home) || selectedRepo(strings.TrimSpace(leaf.GetString("repo", ""))) || selectedProject(leaf.GetString("project", "")) {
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

func (s *Server) validateRebuildSearchSelectors(ctx context.Context, leaf mcp.CallToolRequest, q string) error {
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
				refusal := &rebuildSearchScopeRefusal{code: rebuildMixedRepositories, message: "search names conflicting repositories"}
				if s.searchTouchesRebuild(ctx, leaf, q) {
					return refusal
				}
				return errors.New(refusal.message)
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

const (
	searchSourceSep = "/"
	searchStubSep   = "::"
)

// searchStoredID undoes the selected checkout's ID prefix. A by-ID caller
// must still check that the found row projects back to the requested ID.
func (r *rebuildRead) searchStoredID(id string) string {
	if prefix := r.checkout.searchPrefix; prefix != "" {
		if key, ok := strings.CutPrefix(id, prefix+searchSourceSep); ok {
			return key
		}
		if key, ok := strings.CutPrefix(id, prefix+searchStubSep); ok && (isSearchStdlibModuleID(key) || isSearchStdlibSymbolID(key)) {
			return key
		}
	}
	return id
}

func isSearchStdlibModuleID(id string) bool { return strings.HasPrefix(id, "module::go:") }
func isSearchStdlibSymbolID(id string) bool { return strings.HasPrefix(id, "stdlib::") }

// searchProjectedIDLowerBound is the least possible spelling of a row at
// or after id: canonical/unowned, repo source, or a repo stdlib stub.
func (r *rebuildRead) searchProjectedIDLowerBound(id string) string {
	prefix := r.checkout.searchPrefix
	return min(id, prefix+searchSourceSep+id, prefix+searchStubSep+id)
}

// projectSearchRowIdentity spells a row copy as the Native producer would.
func (r *rebuildRead) projectSearchRowIdentity(row *graph.Node) {
	if r != nil {
		ProjectRebuildRowIdentity(row, r.checkout.RepoPrefix, r.checkout.searchPrefix, r.checkout.searchWorkspace, r.checkout.searchProject)
	}
}

// ProjectRebuildRowIdentity projects a caller-owned row under the wire identity
// of its Native checkout. It does not change snapshot keys or establish ownership.
func ProjectRebuildRowIdentity(row *graph.Node, storedOwner, prefix, workspace, project string) {
	if prefix == "" || row.RepoPrefix != storedOwner {
		return
	}
	if row.FilePath == "" {
		// A pathless node is shared unless its producer assigns a repo.
		// The Go resolver does this for stdlib symbols and their modules.
		switch {
		case row.Kind == graph.KindModule && isSearchStdlibModuleID(row.ID) && row.Meta["role"] == "stdlib":
			projectSearchRepoStub(row, prefix, workspace, project)
		case row.Kind == graph.KindFunction && isSearchStdlibSymbolID(row.ID):
			projectSearchRepoStub(row, prefix, workspace, project)
		}
		return
	}
	if !graph.IsAuditableRepoSourcePath(repoRelativePath(row)) {
		return // Synthetic attribution buckets, not repository source.
	}
	// Registry contracts mint canonical IDs; extracted contracts (e.g. GoFrame routes) do not.
	if row.Kind != graph.KindContract || row.Language != "contract" {
		row.ID = prefix + searchSourceSep + row.ID
	}
	row.FilePath = prefix + "/" + row.FilePath
	row.RepoPrefix = prefix
	row.WorkspaceID = workspace
	row.ProjectID = project
}

// Native warmup backfills missing workspace and project slugs for repo-owned
// resolver stubs as well as for source rows.
func projectSearchRepoStub(row *graph.Node, prefix, workspace, project string) {
	row.ID = prefix + searchStubSep + row.ID
	row.RepoPrefix = prefix
	row.WorkspaceID = workspace
	row.ProjectID = project
}

// projectSearchRow copies a selected candidate. Absolute attribution must
// use the leased (unprefixed) namespace before the row enters Native ranking.
func (s *Server) projectSearchRow(read *rebuildRead, node *graph.Node) *graph.Node {
	row := *node
	row.AbsoluteFilePath = read.absoluteFilePath(node)
	read.projectSearchRowIdentity(&row)
	if row.RepoPrefix == "" && row.FilePath != "" && s.multiIndexer != nil {
		// Native resolves unowned attribution against a sole tracked repo.
		// Synthetic buckets are not files; no worktree stat is needed.
		row.AbsoluteFilePath = ""
		if root, ok := s.multiIndexer.RepoRoot(""); ok {
			row.AbsoluteFilePath = filepath.Join(root, filepath.FromSlash(row.FilePath))
		}
	}
	return &row
}

func (s *Server) projectSearchRows(ctx context.Context, nodes []*graph.Node) []*graph.Node {
	read := rebuildReadFromContext(ctx)
	rows := make([]*graph.Node, len(nodes))
	for i, node := range nodes {
		if node != nil {
			rows[i] = s.projectSearchRow(read, node)
		}
	}
	return rows
}
