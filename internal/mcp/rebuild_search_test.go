package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/embedding"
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
	c := pathkey.CanonicalExistingRoot(t.TempDir())
	gitInitWorktreeRepo(t, c)
	srv, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a"}, config.RepoEntry{Path: b, Name: "b"}, config.RepoEntry{Path: c, Name: "c"})
	// The case exercises cursor routing, not whether a previous test loaded the model.
	srv.symbolRerankEmbedder = func(bool) embedding.Provider { return nil }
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
	srv.pinRebuildSearch = pin
	_ = rebuildWireText(t, search(args), false)
	require.Empty(t, pinned, "an installed opener must not pin a checkout whose opt-in predicate is false")
	selected = true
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
	unregistered := t.TempDir()
	linked := filepath.Join(unregistered, "linked")
	nested := filepath.Join(b, "nested")
	gitInit(t, root, "worktree", "add", "-b", "external", linked)
	gitInit(t, root, "worktree", "add", "-b", "nested", nested)
	require.Empty(t, srv.multiIndexer.RepoForFile(linked))
	require.Equal(t, "b", srv.multiIndexer.RepoForFile(nested), "containment alone would misattribute the nested worktree")
	for _, tc := range []struct {
		name, cwd, query, refusal string
		args                      map[string]any
	}{
		{"selected_unknown_arg", root, "FixtureCursor", `unknown repository "missing"`, map[string]any{"repo": "missing"}},
		{"selected_unknown_inline", root, "FixtureCursor repo:missing", `unknown repository "missing"`, nil},
		{"selected_inline_conflicting_repo", root, "FixtureCursor repo:a", "search names conflicting repositories", map[string]any{"repo": "b"}},
		{"selected_inline_conflicting_project", root, "FixtureCursor project:only-a", "search names conflicting projects", map[string]any{"project": "only-b"}},
		{"selected_saved_scope_and_repo", root, "FixtureCursor", "saved search scope cannot be combined with repo, project or ref", map[string]any{"scope": "saved-a", "repo": "b"}},
		{"selected_repo_excluded_by_project", root, "FixtureCursor", "repo, project and ref do not select the same checkout", map[string]any{"repo": "a", "project": "only-b"}},
		{"outside_primary_inline_conflicting_repo", b, "FixtureCursor repo:a", "search names conflicting repositories", map[string]any{"repo": "b"}},
		{"outside_primary_inline_conflicting_project", b, "FixtureCursor project:only-a", "", map[string]any{"project": "only-b"}},
		{"outside_primary_saved_scope_and_repo", b, "FixtureCursor", "", map[string]any{"scope": "saved-a", "repo": "b"}},
		{"selected_invalid_project", root, "FixtureCursor", "missing", map[string]any{"repo": "a", "project": "missing"}},
		{"outside_primary_explicit_project", b, "FixtureCursor project:only-b", "", map[string]any{"project": "only-a"}},
		{"outside_primary_explicit_ref", b, "FixtureCursor", "", map[string]any{"repo": "missing", "ref": "refs/heads/a"}},
		{"outside_primary_repo_excluded_by_project", b, "FixtureCursor", "", map[string]any{"repo": "a", "project": "only-b"}},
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
		{"outside_primary_valid_repo", b, "FixtureCursor", "selector_conflict", map[string]any{"repo": "a"}},
		{"unregistered_explicit_repo", unregistered, "FixtureCursor", "", map[string]any{"repo": "a"}},
		{"linked_explicit_repo", linked, "FixtureCursor", "", map[string]any{"repo": "a"}},
		{"nested_linked_explicit_repo", nested, "FixtureCursor", "", map[string]any{"repo": "a"}},
		{"mixed_selected_third_inline", b, "FixtureCursor repo:b repo:c repo:a", "mixed_repositories", nil},
		{"mixed_selected_third_after_arg", b, "FixtureCursor repo:c repo:a", "mixed_repositories", map[string]any{"repo": "b"}},
		{"unknown_before_selected", b, "FixtureCursor repo:missing repo:a", `unknown repository "missing"`, nil},
		{"native_third_inline", b, "Canonical repo:b repo:c repo:b", "", nil},
		{"native_third_after_arg", b, "Canonical repo:c repo:b", "", map[string]any{"repo": "b"}},
		{"native_unknown_before_neighbor", b, "Canonical repo:missing repo:b", "", nil},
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
				text := rebuildWireText(t, call(), true)
				switch tc.refusal {
				case "selector_conflict", "mixed_repositories":
					var body map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &body), "expected typed %s, got %s", tc.refusal, text)
					require.Equal(t, tc.refusal, body["error_code"])
					require.NotContains(t, body, "results")
				default:
					require.Contains(t, text, tc.refusal)
				}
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

type failingRebuildSearchCatalog struct{ *store_sqlite.Catalog }

func (f failingRebuildSearchCatalog) CheckoutsByRootPaths(context.Context, []string) ([]store_sqlite.Checkout, error) {
	return nil, errors.New("catalog read failed")
}

func TestRebuildSearchWrongRootCatalogErrorRefuses(t *testing.T) {
	a, b := pathkey.CanonicalExistingRoot(t.TempDir()), pathkey.CanonicalExistingRoot(t.TempDir())
	gitInitWorktreeRepo(t, a)
	gitInitWorktreeRepo(t, b)
	s, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: a, Name: "a"}, config.RepoEntry{Path: b, Name: "b"})
	nested := filepath.Join(b, "linked-a")
	gitInit(t, a, "worktree", "add", "-q", "-b", "linked-a", nested)
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	catalog := store.Catalog()
	ctx := t.Context()
	require.NoError(t, catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID: "family-b", CommonDirIdentity: filepath.Join(b, ".git"), State: "ready",
	}))
	require.NoError(t, catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
		CheckoutID: "checkout-b", FamilyID: "family-b", Incarnation: "inc-b",
		RootPath: b, GitDir: filepath.Join(b, ".git"), State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}))
	s.SetMaterializer(&graphview.Materializer{Store: store, Catalog: catalog})
	checkout, found, err := s.checkoutForRequestPath(ctx, b)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "checkout-b", checkout.CheckoutID)
	s.SetMaterializer(&graphview.Materializer{Store: store, Catalog: failingRebuildSearchCatalog{catalog}})
	s.isRebuildSearchSelected = func(root string) bool { return root == a }

	t.Run("owned_path_refuses", func(t *testing.T) {
		var req mcp.CallToolRequest
		req.Params.Arguments = map[string]any{"repo": "a", "query": "name:Canonical"}
		_, err := s.resolveRebuildSearch(WithSessionCWD(t.Context(), b), req)
		var refusal *rebuildSearchScopeRefusal
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, ErrorCode("read_error"), refusal.code)
		require.Contains(t, refusal.message, "catalog read failed")
	})
	for _, explicit := range []bool{false, true} {
		name := "implicit"
		if explicit {
			name = "explicit"
		}
		t.Run("selected_primary_refuses_"+name, func(t *testing.T) {
			ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), a)
			args := map[string]any{"query": "name:Canonical", "assist": "off", "format": "json"}
			if explicit {
				args["repo"] = "a"
			}
			s.pinRebuildSearch = func(context.Context, string) (RebuildSnapshotPin, error) {
				t.Fatal("a failed checkout lookup cannot pin Full")
				return RebuildSnapshotPin{}, nil
			}
			defer func() { s.pinRebuildSearch = nil }()
			frame := callToolFrame(t, s, ctx, "search_symbols", args)
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, true)), &body))
			require.Equal(t, "read_error", body["error_code"])
			require.Contains(t, body["message"], "catalog read failed")
		})
	}
	t.Run("unregistered_nested_worktree_stays_native", func(t *testing.T) {
		require.Equal(t, "b", s.multiIndexer.RepoForFile(nested), "containment alone points to B")
		ctx := WithSessionCWD(t.Context(), nested)
		args := map[string]any{"repo": "a", "query": "name:Canonical", "assist": "off", "format": "json"}
		baseline := callToolFrame(t, s, ctx, "search_symbols", args)
		s.pinRebuildSearch = func(context.Context, string) (RebuildSnapshotPin, error) {
			t.Fatal("an unregistered nested worktree must not pin Full")
			return RebuildSnapshotPin{}, nil
		}
		require.Equal(t, baseline, callToolFrame(t, s, ctx, "search_symbols", args), "an unregistered nested worktree must keep the Native answer")
	})
}

func TestRebuildSearchWithoutSelectionSkipsResolution(t *testing.T) {
	s, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: t.TempDir(), Name: "a"})
	s.hasRebuildSearchSelection = func() bool { return false }
	s.isRebuildSearchSelected = func(string) bool {
		t.Fatal("default path must not resolve the explicit repository")
		return false
	}
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"repo": "a", "query": "Keeper"}
	scope, err := s.resolveRebuildSearch(t.Context(), req)
	require.NoError(t, err)
	require.Empty(t, scope.root)
}

func TestRebuildSearchAdmittedThenDeselectedRefuses(t *testing.T) {
	stack := newViewStackWithRepos(t, false)
	root := pathkey.CanonicalExistingRoot(stack.repoRoot)
	s := stack.srv
	s.isRebuildSearchSelected = func(path string) bool { return path == root }
	var requests []string
	s.pinRebuildSearch = func(_ context.Context, root string) (RebuildSnapshotPin, error) {
		requests = append(requests, root)
		return RebuildSnapshotPin{}, nil
	}
	ctx := WithSessionCWD(t.Context(), root)
	var body map[string]any
	frame := callToolFrame(t, s, ctx, "search_symbols", map[string]any{"query": "name:Keeper", "format": "json"})
	require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, true)), &body))
	require.Equal(t, []string{root}, requests)
	require.Equal(t, "stale_base", body["error_code"])
	require.NotContains(t, body, "results")
}

func TestRebuildSearchUsesNativeWorktreeView(t *testing.T) {
	stack := newViewStackWithRepos(t, false)
	ctx := t.Context()
	generation, handle, err := stack.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind: "dedicated_graph", GraphID: stack.graphID, LayerID: viewTestDirtyLayerID, CheckoutID: viewTestWorktree,
		GenerationKind: "dirty", BaseGenerationID: stack.commit, TreeOID: "tree-search-worktree", CreatedAt: 5000,
	})
	require.NoError(t, err)
	dirty := viewRepoNode("repo/keep.go::Dirty", "Dirty", graph.KindFunction, "repo/keep.go", 6)
	dirty.WorkspaceID, dirty.ProjectID = "main-ws", "repo"
	handle.AddNode(dirty)
	require.NoError(t, handle.SetFileMasks([]store_sqlite.FileMask{{RepoPrefix: "repo", FilePath: "repo/keep.go", Mode: store_sqlite.OwnershipReplace}}))
	require.NoError(t, stack.store.PublishPayloadGeneration(ctx, generation, 6000))
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, generation, store_sqlite.RouteActive)
	s := stack.srv
	root := pathkey.CanonicalExistingRoot(stack.repoRoot)
	s.isRebuildSearchSelected = func(path string) bool { return path == root }
	var pinned []string
	pin := func(_ context.Context, root string) (RebuildSnapshotPin, error) {
		pinned = append(pinned, root)
		return (RebuildSnapshotPin{CheckoutRoot: root}).WithPilotAdmission(), store_pebble.ErrNotPublished
	}
	for _, tc := range []struct {
		name, cwd, query, want string
		arg                    map[string]any
	}{
		{"worktree_view", stack.worktreeRoot, "name:Dirty", "repo/keep.go::Dirty", nil},
		{"worktree_explicit_repo", stack.worktreeRoot, "name:Dirty", "repo/keep.go::Dirty", map[string]any{"repo": "repo"}},
		{"worktree_inline_repo", stack.worktreeRoot, "name:Dirty repo:repo", "repo/keep.go::Dirty", nil},
		{"worktree_project_conflict", stack.worktreeRoot, "name:Dirty project:p1", "", map[string]any{"project": "p2"}},
		{"worktree_unknown_repo", stack.worktreeRoot, "name:Dirty", "", map[string]any{"repo": "missing"}},
		{"containing_unknown_repo", filepath.Dir(root), "name:Keeper", "", map[string]any{"repo": "missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"query": tc.query, "assist": "off", "format": "json"}
			for k, v := range tc.arg {
				args[k] = v
			}
			ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), tc.cwd)
			call := func() string { return callToolFrame(t, s, ctx, "search_symbols", args) }
			s.pinRebuildSearch = nil
			baseline := call()
			if tc.want != "" {
				require.Contains(t, rebuildWireText(t, baseline, false), tc.want)
			}
			s.pinRebuildSearch = pin
			require.Equal(t, baseline, call(), "opt-in must keep the Native answer")
			require.Empty(t, pinned)
		})
	}
	ctx = WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	primary := callToolFrame(t, s, ctx, "search_symbols", map[string]any{"query": "name:Keeper", "format": "json"})
	require.Contains(t, rebuildWireText(t, primary, true), "not_published")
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

func TestRebuildSearchAttributionUsesSelectedRepo(t *testing.T) {
	outer := pathkey.CanonicalExistingRoot(t.TempDir())
	inner := filepath.Join(outer, "inner")
	gitInitWorktreeRepo(t, outer)
	gitInitWorktreeRepo(t, inner)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(inner, alias); err != nil {
		t.Skipf("directory symlink unavailable: %v", err)
	}
	srv, mi := newWorktreeMCPServer(t, config.RepoEntry{Path: outer, Name: "outer"}, config.RepoEntry{Path: alias, Name: "inner", Workspace: "inner-ws", Project: "inner-project"})
	require.Equal(t, alias, mi.GetMetadata("inner").RootPath)
	_, _, prefix, ok := mi.ScopeForCWD(inner)
	require.True(t, ok)
	require.Equal(t, "outer", prefix, "canonical path lookup must expose the outer repo")
	f := stageRebuildProfile(t, store_pebble.FullProfile, 1, store_pebble.StageSearch, nil)
	srv.pinRebuildSearch = func(context.Context, string) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{CheckoutRoot: inner, Snapshot: f.head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
	}
	ctx := context.WithValue(t.Context(), admittedSearchScopeKey{}, admittedSearchScope{root: inner, prefix: "inner"})
	req := makeReq("search_symbols", map[string]any{"query": "Canonical", "format": "json"})
	call := func(t *testing.T, wantWorkspace, wantProject string) {
		t.Helper()
		result, err, handled := srv.tryRebuildRead(ctx, req, false, false, capabilityRequest{}, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			row := srv.projectSearchRows(ctx, []*graph.Node{{ID: "lib.go::Canonical", FilePath: "lib.go"}})[0]
			require.Equal(t, wantWorkspace, row.WorkspaceID)
			require.Equal(t, wantProject, row.ProjectID)
			return mcp.NewToolResultJSON(map[string]any{"id": row.ID})
		})
		require.NoError(t, err)
		require.True(t, handled)
		require.False(t, result.IsError, viewResultText(t, result))
		require.Contains(t, viewResultText(t, result), "inner/lib.go::Canonical")
	}
	t.Run("alias", func(t *testing.T) { call(t, "inner-ws", "inner-project") })
	t.Run("removed_after_admission", func(t *testing.T) {
		mi.UntrackRepo("inner")
		require.Nil(t, mi.GetIndexer("inner"))
		require.NotPanics(t, func() { call(t, "", "") })
	})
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
	assertRoundTrip := func(t *testing.T, node *graph.Node, nativeID string) {
		t.Helper()
		row := *node
		read.projectSearchRowIdentity(&row)
		require.Equal(t, nativeID, row.ID)
		require.LessOrEqual(t, read.searchProjectedIDLowerBound(node.ID), row.ID, "the production stop must allow every projected spelling")
		stored := *node
		stored.ID = read.searchStoredID(nativeID)
		require.Equal(t, node.ID, stored.ID)
		read.projectSearchRowIdentity(&stored)
		require.Equal(t, nativeID, stored.ID)
	}
	owned := &graph.Node{ID: "probe.go::Needle", FilePath: "probe.go"}
	foreign := &graph.Node{ID: "b/probe.go::Needle", FilePath: "b/probe.go", RepoPrefix: "b"}
	rows := (&Server{}).projectSearchRows(ctx, []*graph.Node{owned, foreign, nil})
	require.Len(t, rows, 3)
	require.Equal(t, "a/probe.go::Needle", rows[0].ID)
	require.Equal(t, "a/probe.go", rows[0].FilePath)
	require.Equal(t, filepath.Join(root, "probe.go"), rows[0].AbsoluteFilePath)
	require.Equal(t, "ws", rows[0].WorkspaceID)
	require.Equal(t, "proj", rows[0].ProjectID)
	require.Equal(t, foreign, rows[1])
	require.Nil(t, rows[2])
	assertRoundTrip(t, owned, "a/probe.go::Needle")
	assertRoundTrip(t, foreign, foreign.ID)
	require.False(t, strings.HasPrefix(owned.ID, "a/"), "snapshot row must not be mutated")

	t.Run("global", func(t *testing.T) {
		other := t.TempDir()
		gitInitWorktreeRepo(t, root)
		gitInitWorktreeRepo(t, other)
		srv, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a"}, config.RepoEntry{Path: other, Name: "b"})
		global := &graph.Node{ID: "external-call::dep::example.invalid/lib", FilePath: "external-call::dep:example.invalid/lib"}
		got := srv.projectSearchRows(ctx, []*graph.Node{global})
		require.Equal(t, []*graph.Node{global}, got, "unowned attribution is ambiguous with two repositories")
		assertRoundTrip(t, global, global.ID)
	})
	t.Run("pathless_attribution", func(t *testing.T) {
		for _, node := range []*graph.Node{
			{ID: "module::go:example.invalid/lib", Kind: graph.KindModule, Language: "go", Meta: map[string]any{"role": "dep"}},
			{ID: "module::npm:fmt", Kind: graph.KindModule, Language: "javascript", Meta: map[string]any{"role": "stdlib"}},
			{ID: "module::go:fmt", Kind: graph.KindString, Language: "go", Meta: map[string]any{"role": "stdlib"}},
			{ID: "stdlib::fmt::Println", Kind: graph.KindString, Language: "go"},
			{ID: "dep::example.invalid/lib::Run", Kind: graph.KindFunction, Language: "go"},
			{ID: "external::example.invalid/lib::Run", Kind: graph.KindFunction, Language: "go"},
		} {
			got := (&Server{}).projectSearchRows(ctx, []*graph.Node{node})[0]
			require.Equal(t, node, got, node.ID)
			assertRoundTrip(t, node, node.ID)
		}
	})
	t.Run("extracted_config_key", func(t *testing.T) {
		extracted := &graph.Node{ID: "cfg::env::PORT", FilePath: "settings.go", Kind: graph.KindConfigKey, Language: "go"}
		got := (&Server{}).projectSearchRows(ctx, []*graph.Node{extracted})[0]
		require.Equal(t, "a/"+extracted.ID, got.ID)
		assertRoundTrip(t, extracted, "a/"+extracted.ID)
	})
	t.Run("unowned_absolute_path", func(t *testing.T) {
		lookupRoot := t.TempDir()
		gitInitWorktreeRepo(t, lookupRoot)
		srv, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: lookupRoot, Name: "a"})
		pathless := &graph.Node{ID: "string::process::exec.Command", Kind: graph.KindString}
		synthetic := &graph.Node{ID: "external-call::dep::example.invalid/lib", FilePath: "external-call::dep:example.invalid/lib"}
		rows := srv.projectSearchRows(ctx, []*graph.Node{pathless, synthetic})
		require.Equal(t, pathless, rows[0])
		require.Equal(t, filepath.Join(lookupRoot, synthetic.FilePath), rows[1].AbsoluteFilePath)
		assertRoundTrip(t, pathless, pathless.ID)
		assertRoundTrip(t, synthetic, synthetic.ID)
	})
	t.Run("stdlib", func(t *testing.T) {
		for _, n := range []*graph.Node{
			{ID: "module::go:fmt", Kind: graph.KindModule, Language: "go", Meta: map[string]any{"role": "stdlib"}},
			{ID: "stdlib::fmt::Println", Kind: graph.KindFunction, Language: "go"},
		} {
			assertRoundTrip(t, n, "a::"+n.ID)
		}
	})
	t.Run("canonical_contract", func(t *testing.T) {
		contract := &graph.Node{ID: "http::GET::/example", Kind: graph.KindContract, Language: "contract", FilePath: "probe.go"}
		assertRoundTrip(t, contract, contract.ID)
		// A repository whose name is also a contract scheme is not an ID prefix here.
		readWithSchemePrefix := *read
		readWithSchemePrefix.checkout.searchPrefix = "http"
		require.Equal(t, contract.ID, readWithSchemePrefix.searchStoredID(contract.ID))
	})
}

func TestRebuildSearchProjectionKeepsRowsAfterNil(t *testing.T) {
	read := &rebuildRead{checkout: RebuildSnapshotPin{CheckoutRoot: t.TempDir(), searchPrefix: "a"}}
	ctx := context.WithValue(t.Context(), rebuildReadKey{}, read)
	rows := (&Server{}).projectSearchRows(ctx, []*graph.Node{nil, {ID: "b", FilePath: "b.go"}})
	require.Nil(t, rows[0])
	require.NotNil(t, rows[1], "row after nil must remain in the result")
	require.Equal(t, "a/b", rows[1].ID)
}

func TestRebuildSearchSelectorTouchesWithoutSessionHome(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	gitInitWorktreeRepo(t, root)
	s, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a", Ref: "refs/heads/a"})
	catalogStore, err := store_sqlite.Open(filepath.Join(t.TempDir(), "routes.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalogStore.Close()) })
	seedViewCatalog(t, catalogStore, "graph-test-a", root, t.TempDir())
	base, found, err := catalogStore.Catalog().GetDedicatedGraph(t.Context(), "graph-test-a")
	require.NoError(t, err)
	require.True(t, found)
	base.RepoPrefix = "a"
	require.NoError(t, catalogStore.Catalog().UpsertDedicatedGraph(t.Context(), base))
	s.SetMaterializer(&graphview.Materializer{Store: catalogStore, Catalog: catalogStore.Catalog()})
	// Use the registered checkout directly, without a session default to mask selectors.
	s.session = nil
	ctx := WithSessionCWD(t.Context(), root)
	s.isRebuildSearchSelected = func(p string) bool { return p == root }
	gotRoot, err := s.selectedSearchRootForCWD(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, root, gotRoot)
	s.scopesOnce.Do(func() {
		s.scopes = &scopeStore{byName: map[string]SavedScope{"only-a": {Name: "only-a", Repos: []string{"a"}}}}
	})
	var leaf mcp.CallToolRequest
	require.True(t, s.searchTouchesRebuild(ctx, leaf, "repo:a"), "inline repo touches the checked route")
	leaf.Params.Arguments = map[string]any{"ref": "refs/heads/a"}
	require.True(t, s.searchTouchesRebuild(ctx, leaf, ""), "ref touches the checked route")
	leaf.Params.Arguments = map[string]any{"scope": "only-a"}
	require.True(t, s.searchTouchesRebuild(ctx, leaf, ""), "saved scope touches the checked route")
}

func TestRebuildSearchRepoKeepsExplicitWildcard(t *testing.T) {
	resolved := ResolvedScope{Applied: "repo:a", RepoAllow: map[string]bool{"a": true}}
	require.Empty(t, rebuildSearchRepo(resolved, "", "*"), "an inline wildcard must not select Full")
	require.Equal(t, "a", rebuildSearchRepo(resolved, "a", "*"), "the explicit repo takes precedence")
}

func TestRebuildSearchScopeUsesAdmittedOwner(t *testing.T) {
	s, _ := newWorktreeMCPServer(t, config.RepoEntry{Path: t.TempDir(), Name: "a"})
	want := ResolvedScope{Applied: "repo:a", RepoAllow: map[string]bool{"a": true}}
	ctx := context.WithValue(t.Context(), admittedSearchScopeKey{}, admittedSearchScope{root: t.TempDir(), resolved: want})
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"repo": "unknown"}
	got, refusal := s.resolveSearchScope(ctx, req, fieldQuery{})
	require.Nil(t, refusal, "an admitted request must reuse its saved scope")
	require.Equal(t, want, got)
}

func TestRebuildSearchLeavesOrdinaryScopeErrorsToNative(t *testing.T) {
	s := &Server{}
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"scope": "no-such-scope"}
	ctx := t.Context()
	_, err := s.resolveScopeForRequest(ctx, req, IntentLocate)
	require.ErrorContains(t, err, `unknown scope "no-such-scope"`)
	scope, err := s.resolveRebuildSearch(ctx, req)
	require.NoError(t, err, "the Native resolver owns ordinary scope errors")
	require.Empty(t, scope.root)
}
