package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestRebuildPilotSelectionPrecedesNativePage(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	gitInitWorktreeRepo(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "probe.go"), []byte("package lib\n\nfunc FixtureCursorAlpha() {}\nfunc FixtureCursorBeta() {}\n"), 0o600))
	b := pathkey.CanonicalExistingRoot(t.TempDir())
	gitInitWorktreeRepo(t, b)
	srv, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a"}, config.RepoEntry{Path: b, Name: "b"})
	catalogStore, err := store_sqlite.Open(filepath.Join(t.TempDir(), "routes.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalogStore.Close()) })
	seedViewCatalog(t, catalogStore, "graph-test-a", root, t.TempDir())
	base, found, err := catalogStore.Catalog().GetDedicatedGraph(t.Context(), "graph-test-a")
	require.NoError(t, err)
	require.True(t, found)
	base.RepoPrefix = "a"
	require.NoError(t, catalogStore.Catalog().UpsertDedicatedGraph(t.Context(), base))
	srv.SetMaterializer(&graphview.Materializer{Store: catalogStore, Catalog: catalogStore.Catalog()})
	backend := newOrderedBackend()
	backend.put("FixtureCursor", "a/probe.go::FixtureCursorAlpha", "a/probe.go::FixtureCursorBeta")
	srv.engine.SetSearch(backend)
	var selected bool
	var pinned []string
	srv.isRebuildSearchSelected = func(path string) bool { return selected && path == root }
	pin := func(_ context.Context, checkout string) (RebuildSnapshotPin, error) {
		pinned = append(pinned, checkout)
		if checkout == root && selected {
			return (RebuildSnapshotPin{CheckoutRoot: root}).WithPilotAdmission(), store_pebble.ErrNotPublished
		}
		return RebuildSnapshotPin{}, nil
	}
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	args := map[string]any{"query": "FixtureCursor", "repo": "a", "limit": 1, "assist": "off", "format": "json"}
	search := func(args map[string]any) string { return callToolFrame(t, srv, ctx, "search_symbols", args) }
	var first struct {
		NextCursor string `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, search(args), false)), &first))
	require.NotEmpty(t, first.NextCursor)
	cursor := map[string]any{"query": "FixtureCursor", "repo": "a", "limit": 1, "assist": "off", "format": "json", "cursor": first.NextCursor}
	second := rebuildWireText(t, search(cursor), false)
	require.Contains(t, second, "FixtureCursorBeta")
	require.Equal(t, second, rebuildWireText(t, search(cursor), false))
	selected = true
	srv.pinRebuildSearch = pin
	for _, tc := range []struct {
		name string
		args map[string]any
	}{{"lookup", args}, {"cursor", cursor}} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, search(tc.args), true)), &body))
			require.Equal(t, "not_published", body["error_code"])
			require.NotContains(t, body, "results")
			require.Equal(t, []string{root}, pinned)
			pinned = nil
		})
	}

	gc := srv.configManager.Global()
	gc.Repos[0].Ref = "refs/heads/a"
	gc.Repos[1].Ref = "refs/heads/b"
	gc.Projects = map[string]config.ProjectConfig{
		"only-a": {Repos: []config.RepoEntry{gc.Repos[0]}},
		"only-b": {Repos: []config.RepoEntry{gc.Repos[1]}},
	}
	srv.scopesOnce.Do(func() {
		srv.scopes = &scopeStore{byName: map[string]SavedScope{
			"saved-a": {Name: "saved-a", Repos: []string{"a"}},
			"saved-b": {Name: "saved-b", Repos: []string{"b"}},
		}}
	})
	for _, tc := range []struct {
		name, cwd, query, refusal string
		args                      map[string]any
	}{
		{"selected_unknown_arg", root, "FixtureCursor", `unknown repository "missing"`, map[string]any{"repo": "missing"}},
		{"selected_unknown_inline", root, "FixtureCursor repo:missing", `unknown repository "missing"`, nil},
		{"selected_inline_conflicting_repo", b, "FixtureCursor repo:a", "search names conflicting repositories", map[string]any{"repo": "b"}},
		{"selected_inline_conflicting_project", b, "FixtureCursor project:only-a", "search names conflicting projects", map[string]any{"project": "only-b"}},
		{"selected_saved_scope_and_repo", b, "FixtureCursor", "saved search scope cannot be combined", map[string]any{"scope": "saved-a", "repo": "b"}},
		{"selected_invalid_project", root, "FixtureCursor", "missing", map[string]any{"repo": "a", "project": "missing"}},
		{"selected_repo_excluded_by_project", root, "FixtureCursor", "repo, project and ref do not select the same checkout", map[string]any{"repo": "a", "project": "only-b"}},
		{"selected_repo_excluded_by_ref", root, "FixtureCursor", "repo, project and ref do not select the same checkout", map[string]any{"repo": "a", "ref": "refs/heads/b"}},
		{"native_unknown_arg", b, "Canonical", "", map[string]any{"repo": "missing"}},
		{"native_unknown_inline", b, "Canonical repo:missing", "", nil},
		{"native_inline_conflicting_repo", b, "Canonical repo:*", "", map[string]any{"repo": "b"}},
		{"native_inline_conflicting_project", b, "Canonical project:missing", "", map[string]any{"project": "only-b"}},
		{"native_repo_excluded_by_project", b, "Canonical", "", map[string]any{"repo": "b", "project": "missing"}},
		{"native_repo_excluded_by_ref", b, "Canonical", "", map[string]any{"repo": "b", "ref": "refs/heads/missing"}},
		{"native_saved_scope_and_repo", b, "Canonical", "", map[string]any{"scope": "saved-b", "repo": "b"}},
		{"native_wildcard", root, "FixtureCursor", "", map[string]any{"repo": "*"}},
		{"native_project", root, "FixtureCursor", "", map[string]any{"project": "only-a"}},
		{"native_workspace", root, "FixtureCursor", "", map[string]any{"workspace": "a"}},
		{"native_neighbor", b, "Canonical", "", map[string]any{"repo": "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"query": tc.query, "assist": "off", "format": "json", "limit": 20}
			for k, v := range tc.args {
				args[k] = v
			}
			ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), tc.cwd)
			call := func() string { return callToolFrame(t, srv, ctx, "search_symbols", args) }
			pinned = nil
			if tc.refusal != "" {
				selected = true
				require.Contains(t, rebuildWireText(t, call(), true), tc.refusal)
			} else {
				srv.pinRebuildSearch = nil
				want := call()
				srv.pinRebuildSearch = pin
				require.Equal(t, want, call(), "opt-in changed the Native frame")
			}
			require.Empty(t, pinned, "non-selected requests must not try to pin")
		})
	}
}

func TestRebuildSearchUsesNativeWorktreeView(t *testing.T) {
	stack := newViewStack(t)
	s := stack.srv
	root := pathkey.CanonicalExistingRoot(stack.repoRoot)
	selected := false
	s.isRebuildSearchSelected = func(path string) bool { return selected && path == root }
	var pinned []string
	s.pinRebuildSearch = func(_ context.Context, root string) (RebuildSnapshotPin, error) {
		pinned = append(pinned, root)
		if selected {
			return (RebuildSnapshotPin{CheckoutRoot: root}).WithPilotAdmission(), store_pebble.ErrNotPublished
		}
		return RebuildSnapshotPin{}, nil
	}
	args := map[string]any{"query": "Dirty", "assist": "off", "format": "json"}
	call := func(cwd string) *mcp.CallToolResult {
		result, err := stack.callWithView(t, cwd, "search_symbols", args, func(ctx context.Context) (*mcp.CallToolResult, error) {
			row := s.readerFor(ctx).GetNode("repo/keep.go::Dirty")
			require.NotNil(t, row, "the Native routed view owns this row")
			return mcp.NewToolResultJSON(map[string]any{"id": row.ID})
		})
		require.NoError(t, err)
		return result
	}
	baseline := call(stack.worktreeRoot)
	require.False(t, baseline.IsError, viewResultText(t, baseline))
	require.Contains(t, viewResultText(t, baseline), "repo/keep.go::Dirty")
	selected = true
	pinned = nil
	require.Equal(t, baseline, call(stack.worktreeRoot), "automatic view must keep its Native answer")
	require.Empty(t, pinned)
	primary := call(root)
	require.True(t, primary.IsError)
	require.Contains(t, viewResultText(t, primary), "not_published")
	require.Equal(t, []string{root}, pinned)
}

func TestRebuildSearchPreservesSessionCWD(t *testing.T) {
	stack := newViewStack(t)
	root := pathkey.CanonicalExistingRoot(stack.repoRoot)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	stack.srv.isRebuildSearchSelected = func(path string) bool { return path == root }
	var pinRoot, pinCWD string
	stack.srv.pinRebuildSearch = func(ctx context.Context, checkout string) (RebuildSnapshotPin, error) {
		pinRoot, pinCWD = checkout, SessionCWDFromContext(ctx)
		return (RebuildSnapshotPin{CheckoutRoot: root}).WithPilotAdmission(), store_pebble.ErrNotPublished
	}
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), alias)
	frame := callToolFrame(t, stack.srv, ctx, "search_symbols", map[string]any{"query": "Keeper", "repo": "repo", "format": "json"})
	require.Contains(t, rebuildWireText(t, frame, true), "not_published")
	require.Equal(t, root, pinRoot)
	require.Equal(t, alias, pinCWD)
}

func TestRebuildSearchRepoScope(t *testing.T) {
	for _, tc := range []struct {
		name, applied, repo, want string
		allowed                   map[string]bool
	}{
		{"repo", "repo:a", "a", "a", map[string]bool{"a": true}},
		{"wildcard", "repo:a", "*", "", map[string]bool{"a": true}},
		{"workspace_singleton", "workspace", "", "", map[string]bool{"a": true}},
		{"project_singleton", "project:p", "", "", map[string]bool{"a": true}},
		{"non_singleton", "repo:a", "a", "", map[string]bool{"a": true, "b": true}},
		{"wrong_owner", "repo:a", "a", "", map[string]bool{"b": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, rebuildSearchRepo(ResolvedScope{Applied: tc.applied, RepoAllow: tc.allowed}, tc.repo, ""))
		})
	}
}

func TestRebuildSearchProjectsOwnedRowsOnly(t *testing.T) {
	root := t.TempDir()
	read := &rebuildRead{checkout: RebuildSnapshotPin{
		CheckoutRoot: root, searchPrefix: "a", searchWorkspace: "ws", searchProject: "proj",
	}}
	ctx := context.WithValue(t.Context(), rebuildReadKey{}, read)
	owned := &graph.Node{ID: "probe.go::Needle", FilePath: "probe.go"}
	pathless := &graph.Node{ID: "external::dep"}
	foreign := &graph.Node{ID: "b/probe.go::Needle", FilePath: "b/probe.go", RepoPrefix: "b"}
	rows := (&Server{}).projectSearchRows(ctx, []*graph.Node{owned, pathless, foreign, nil})
	require.Len(t, rows, 4)
	require.Equal(t, "a/probe.go::Needle", rows[0].ID)
	require.Equal(t, "a/probe.go", rows[0].FilePath)
	require.Equal(t, filepath.Join(root, "probe.go"), rows[0].AbsoluteFilePath)
	require.Equal(t, "ws", rows[0].WorkspaceID)
	require.Equal(t, "proj", rows[0].ProjectID)
	require.Equal(t, "a/", rows[1].FilePath)
	require.Equal(t, "a/external::dep", rows[1].ID)
	require.Empty(t, rows[1].AbsoluteFilePath)
	require.Equal(t, foreign, rows[2])
	require.Nil(t, rows[3])
	require.False(t, strings.HasPrefix(owned.ID, "a/"), "snapshot row must not be mutated")
}
