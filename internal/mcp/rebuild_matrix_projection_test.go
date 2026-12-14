package mcp

import (
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func TestRebuildSearchOnlyRepoScopeSelectsMatchingSingleton(t *testing.T) {
	resolved := ResolvedScope{Applied: "workspace", RepoAllow: map[string]bool{"workspace": true}}
	require.Empty(t, rebuildSearchRepo(resolved, "", ""), "a workspace scope is not a repo scope even when the name matches")
	resolved.Applied = "repo:workspace"
	require.Equal(t, "workspace", rebuildSearchRepo(resolved, "", ""))
}

func TestRebuildProjectionPrefixesNonContractKindWithContractLanguage(t *testing.T) {
	read := rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a"}}
	row := graph.Node{ID: "topic::Shipping", Kind: graph.KindTopic, Language: "contract", FilePath: "src/topic.ts"}
	read.projectSearchRowIdentity(&row)
	require.Equal(t, "a/topic::Shipping", row.ID, "the registry ID exception is only for contract rows")
	require.Equal(t, "a/src/topic.ts", row.FilePath)
}

func TestRebuildTouchDoesNotInterpretUnrelatedFieldAsRepoOrProject(t *testing.T) {
	s, root := newSelectorBranchFixture(t)
	catalog, err := store_sqlite.Open(filepath.Join(t.TempDir(), "routes.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	seedViewCatalog(t, catalog, "graph-test-a", root, t.TempDir())
	base, found, err := catalog.Catalog().GetDedicatedGraph(t.Context(), "graph-test-a")
	require.NoError(t, err)
	require.True(t, found)
	base.RepoPrefix = "a"
	require.NoError(t, catalog.Catalog().UpsertDedicatedGraph(t.Context(), base))
	s.SetMaterializer(&graphview.Materializer{Store: catalog, Catalog: catalog.Catalog()})
	s.session = nil
	s.isRebuildSearchSelected = func(path string) bool { return path == root }
	ctx := WithSessionCWD(t.Context(), root)
	var req mcp.CallToolRequest
	require.True(t, s.searchTouchesRebuild(ctx, req, "Needle repo:a"))
	require.True(t, s.searchTouchesRebuild(ctx, req, "Needle project:project-a"))
	require.False(t, s.searchTouchesRebuild(ctx, req, "Needle lang:a"), "a language field is not a repository selector")
	require.False(t, s.searchTouchesRebuild(ctx, req, "Needle lang:project-a"), "a language field is not a project selector")
}
