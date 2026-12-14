package mcp

import (
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
)

func newSelectorBranchFixture(t *testing.T) (*Server, string) {
	t.Helper()
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	gitInitWorktreeRepo(t, root)
	entry := config.RepoEntry{Path: root, Name: "a", Ref: "refs/heads/a"}
	s, _ := newWorktreeMCPServer(t, entry)
	s.configManager.Global().Projects = map[string]config.ProjectConfig{"project-a": {Repos: []config.RepoEntry{entry}}}
	return s, root
}

func TestRebuildSearchValidatesEachSelectorClass(t *testing.T) {
	s, _ := newSelectorBranchFixture(t)
	for _, tc := range []struct {
		name  string
		args  map[string]any
		query string
		want  string
	}{
		{name: "repo absent"},
		{name: "empty repo token", query: "Needle repo:"},
		{name: "one inline repo", query: "Needle repo:a"},
		{name: "one inline project", query: "Needle project:project-a"},
		{name: "unknown inline repo", query: "Needle repo:missing", want: "unknown repository"},
		{name: "conflicting inline project", args: map[string]any{"project": "project-a"}, query: "Needle project:other", want: "conflicting projects"},
		{name: "combined selectors", args: map[string]any{"repo": "a", "project": "project-a"}},
		{name: "diff selector", args: map[string]any{"scope": "staged", "repo": "a"}},
		{name: "saved scope with project", args: map[string]any{"scope": "scope-a", "project": "project-a"}, want: "saved search scope"},
		{name: "saved scope with ref", args: map[string]any{"scope": "scope-a", "ref": "refs/heads/a"}, want: "saved search scope"},
		{name: "project alone", args: map[string]any{"project": "project-a"}},
		{name: "unknown joined project", args: map[string]any{"repo": "a", "project": "unknown"}, want: "project not found"},
		{name: "unmatched joined ref", args: map[string]any{"repo": "a", "ref": "refs/heads/unknown"}, want: "do not select the same checkout"},
		{name: "wildcard not concrete", args: map[string]any{"repo": "*", "project": "project-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var leaf mcp.CallToolRequest
			leaf.Params.Arguments = tc.args
			err := s.validateRebuildSearchSelectors(leaf, tc.query)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want, "selector refusal")
			} else {
				require.NoError(t, err, "valid selector")
			}
		})
	}
}

func TestRebuildSearchChecksNonHomeTouchSelectorsSeparately(t *testing.T) {
	s, root := newSelectorBranchFixture(t)
	st, err := store_sqlite.Open(filepath.Join(t.TempDir(), "routes.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	seedViewCatalog(t, st, "graph-test-a", root, t.TempDir())
	base, found, err := st.Catalog().GetDedicatedGraph(t.Context(), "graph-test-a")
	require.NoError(t, err)
	require.True(t, found)
	base.RepoPrefix = "a"
	require.NoError(t, st.Catalog().UpsertDedicatedGraph(t.Context(), base))
	s.SetMaterializer(&graphview.Materializer{Store: st, Catalog: st.Catalog()})
	s.session = nil
	s.isRebuildSearchSelected = func(p string) bool { return p == root }
	s.scopesOnce.Do(func() {
		s.scopes = &scopeStore{byName: map[string]SavedScope{"staged": {Name: "staged", Repos: []string{"a"}}}}
	})
	ctx := WithSessionCWD(t.Context(), root)
	for _, tc := range []struct {
		args  map[string]any
		query string
		want  bool
	}{
		{args: map[string]any{"repo": "a"}, want: true},
		{args: map[string]any{"project": "project-a"}, want: true},
		{query: "Needle project:project-a", want: true},
		{args: map[string]any{"scope": "staged"}},
	} {
		var leaf mcp.CallToolRequest
		leaf.Params.Arguments = tc.args
		require.Equal(t, tc.want, s.searchTouchesRebuild(ctx, leaf, tc.query), "touch for args=%v query=%q", tc.args, tc.query)
	}
}
