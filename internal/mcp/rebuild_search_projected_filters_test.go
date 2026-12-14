package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestSelectedSearchFitsProjectedRowsThroughPrimaryAndRelaxedFilters(t *testing.T) {
	s, root, read := newRebuildParityServer(t, false)
	s.engine.SetRerank(nil)
	row := paritySearchFunction("a.go::Needle", "Needle", "a.go")
	head := publishRebuildRankingSearch(t, []*graph.Node{row}, nil, map[string]string{row.ID: "Needle"})
	read.snapshot = head.OpenSnapshotWithPublicationID()
	t.Cleanup(func() { require.NoError(t, read.snapshot.Close()) })
	read.engine = s.engine.WithSnapshotSearch(t.Context(), read.snapshot)
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	ctx = context.WithValue(ctx, rebuildReadKey{}, read)
	ctx = context.WithValue(ctx, admittedSearchScopeKey{}, admittedSearchScope{root: root, resolved: ResolvedScope{Applied: "repo:a", RepoAllow: map[string]bool{"a": true}}})
	for _, tc := range []struct {
		kind    string
		relaxed bool
	}{{"function", false}, {"class", true}} {
		t.Run(tc.kind, func(t *testing.T) {
			var req mcp.CallToolRequest
			req.Params.Name = "search_symbols"
			req.Params.Arguments = map[string]any{"query": "Needle", "kind": tc.kind, "cursor": "0", "format": "json", "assist": "off"}
			res, err := s.handleSearchSymbols(ctx, req)
			require.NoError(t, err)
			require.False(t, res.IsError)
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &body))
			require.Contains(t, rebuildRankingIDs(body), "a/"+row.ID, "the projected checkout must survive the filter")
			if tc.relaxed {
				require.Equal(t, true, body["filters_relaxed"])
			} else {
				require.NotContains(t, body, "filters_relaxed", "matching kind must survive the primary repo filter")
			}
		})
	}
}

func TestSelectedSearchSuppressesRegistryRowsWhenContractRuntimeOwnsThem(t *testing.T) {
	s, root, read := newRebuildParityServer(t, false)
	s.contractAnalysisRuntime = &ContractAnalysisRuntime{}
	s.engine.SetRerank(nil)
	row := paritySearchFunction("a.go::Needle", "Needle", "a.go")
	contract := &graph.Node{ID: "http::GET::/needle", Kind: graph.KindContract, Language: "contract", Name: "Needle", FilePath: "a.go"}
	head := publishRebuildRankingSearch(t, []*graph.Node{row, contract}, nil, map[string]string{row.ID: "Needle", contract.ID: "Needle"})
	read.snapshot = head.OpenSnapshotWithPublicationID()
	t.Cleanup(func() { require.NoError(t, read.snapshot.Close()) })
	read.engine = s.engine.WithSnapshotSearch(t.Context(), read.snapshot)
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	ctx = context.WithValue(ctx, rebuildReadKey{}, read)
	ctx = context.WithValue(ctx, admittedSearchScopeKey{}, admittedSearchScope{root: root, resolved: ResolvedScope{Applied: "repo:a", RepoAllow: map[string]bool{"a": true}}})
	var req mcp.CallToolRequest
	req.Params.Name = "search_symbols"
	req.Params.Arguments = map[string]any{"query": "Needle", "format": "json", "assist": "off"}
	res, err := s.handleSearchSymbols(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &body))
	require.Equal(t, []string{"a/" + row.ID}, rebuildRankingIDs(body), "optional search must not surface a raw contract row")
}
