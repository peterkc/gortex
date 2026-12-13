package mcp

import (
	"context"
	"fmt"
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
		return admittedSearchScope{}, fmt.Errorf("unknown repository %q", repo)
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
				return admittedSearchScope{}, fmt.Errorf("unknown repository %q", val)
			}
			if repoPrefix != "" && prefix != repoPrefix {
				return admittedSearchScope{}, fmt.Errorf("search names conflicting repositories")
			}
			repoPrefix = prefix
		case "project":
			if project != "" && val != project {
				return admittedSearchScope{}, fmt.Errorf("search names conflicting projects")
			}
			project = val
		}
	}
	ref := strings.TrimSpace(leaf.GetString("ref", ""))
	named := strings.TrimSpace(leaf.GetString("scope", ""))
	if named != "" && !gitDiffScopes[named] && (repoPrefix != "" || project != "" || ref != "") {
		return admittedSearchScope{}, fmt.Errorf("saved search scope cannot be combined with repo, project or ref")
	}
	if repoPrefix != "" && (project != "" || ref != "") {
		// The ordinary resolver short-circuits on a repo argument. Check
		// the other raw selectors before it can narrow them away.
		allowed, err := s.resolveRepoFilterArgs("", project, ref, false)
		if err != nil {
			return admittedSearchScope{}, err
		}
		if repoPrefix != "*" && !allowed[repoPrefix] {
			return admittedSearchScope{}, fmt.Errorf("repo, project and ref do not select the same checkout")
		}
	}
	resolved, err := s.resolveScopeForRequest(ctx, requestWithInlineScopeClauses(leaf, fq), IntentLocate)
	if err != nil {
		return admittedSearchScope{}, err
	}
	out := admittedSearchScope{resolved: resolved}
	// Only a repo scope can select Full here. A workspace or wildcard
	// stays Native even when it happens to contain just one checkout.
	if len(resolved.RepoAllow) != 1 || repoPrefix == "*" || s.multiIndexer == nil {
		return out, nil
	}
	prefix := strings.TrimPrefix(resolved.Applied, "repo:")
	if prefix == resolved.Applied || !resolved.RepoAllow[prefix] {
		return out, nil
	}
	if meta := s.multiIndexer.GetMetadata(prefix); meta != nil {
		out.root, out.prefix = pathkey.CanonicalExistingRoot(meta.RootPath), prefix
	}
	return out, nil
}

func (s *Server) resolveSearchScope(ctx context.Context, leaf mcp.CallToolRequest, fq fieldQuery) (ResolvedScope, *mcp.CallToolResult) {
	if scope, ok := ctx.Value(admittedSearchScopeKey{}).(admittedSearchScope); ok {
		return scope.resolved, nil
	}
	return s.resolveScope(ctx, requestWithInlineScopeClauses(leaf, fq), IntentLocate)
}

// Apply Native spelling only to response copies, after owner authorization.
// Absolute attribution was computed in the leased (unprefixed) namespace.
func (s *Server) projectSearchRows(ctx context.Context, nodes []*graph.Node) []*graph.Node {
	rows := s.withAbsPaths(ctx, nodes)
	read := rebuildReadFromContext(ctx)
	if read == nil || read.checkout.searchPrefix == "" {
		return rows
	}
	prefix := read.checkout.searchPrefix
	for _, row := range rows {
		if row != nil && row.FilePath != "" && row.RepoPrefix == read.checkout.RepoPrefix {
			row.ID = prefix + "/" + row.ID
			row.FilePath = prefix + "/" + row.FilePath
			row.RepoPrefix = prefix
		}
	}
	return rows
}
