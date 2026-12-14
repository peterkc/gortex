package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestSelectedCentralityNotifiesRequestObserver(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var observations int
	r := &rerank.Context{ObserveTiming: func(rerank.Timing) { observations++ }}
	(&Server{}).setBoundedRerankCentrality(ctx, r)
	_ = r.BatchedCentrality(nil, nil)
	require.Equal(t, 1, observations, "the bounded walk reports completion even when cancelled")
}

type foldedCandidateOptionProbe struct {
	*graph.Graph
	filter graph.NameSearchFilter
}

func (p *foldedCandidateOptionProbe) FindFoldedNameCandidatesContext(_ context.Context, _ string, _ int, filter graph.NameSearchFilter) ([]*graph.Node, bool, error) {
	p.filter = filter
	return nil, false, nil
}

func TestFoldedNameLookupRequestsFullClassification(t *testing.T) {
	p := &foldedCandidateOptionProbe{Graph: graph.New()}
	_, _, err := nameOnlySymbolCandidates(t.Context(), p, "Needle", 1, query.QueryOptions{SearchFullNameNodes: true})
	require.NoError(t, err)
	require.True(t, p.filter.FullNode, "pathless ownership classification needs full rows")
}

func TestNativeSymbolPageAbsolutizesCandidatePaths(t *testing.T) {
	s, root, _ := newRebuildParityServer(t, false)
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"query": "Needle", "limit": 1, "format": "json"}
	row := &graph.Node{ID: "a/lib.go::Needle", Name: "Needle", Kind: graph.KindFunction, RepoPrefix: "a", FilePath: "a/lib.go"}
	ctx := WithSessionCWD(t.Context(), root)
	res, err := s.publishSymbolPage(ctx, req, map[string]any{}, []*graph.Node{row}, nil, 1, false, ResolvedScope{}, "Needle")
	require.NoError(t, err)
	require.False(t, res.IsError)
	body := res.StructuredContent.(map[string]any)
	result := body["results"].([]any)[0].(map[string]any)
	require.Equal(t, filepath.Join(root, "lib.go"), result["absolute_file_path"])
}

func TestSearchExpansionRescueRejectsProjectedOutOfScope(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "lib.go::Rescue", Name: "rescue", Kind: graph.KindFunction})
	eng := query.NewEngine(g)
	eng.SetSearch(newOrderedBackend())
	eng.SetRerank(nil)
	opts := query.QueryOptions{
		SearchProjectNode: func(n *graph.Node) *graph.Node {
			row := *n
			row.ID, row.RepoPrefix = "b/"+n.ID, "b"
			return &row
		},
		SearchProjectedScope: graph.NodeScope{RepoAllow: map[string]bool{"a": true}},
	}
	got, _ := fetchAndMergeBM25TimedContext(t.Context(), eng, "unmatched", []string{"rescue", "unmatched"}, 1, opts, nil)
	require.Empty(t, got, "exact expansion must not rescue rows outside the projected scope")
}
