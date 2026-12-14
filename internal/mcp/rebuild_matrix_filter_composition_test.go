package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func matrixSearchReply(t *testing.T, s *Server, ctx context.Context, args map[string]any) map[string]any {
	t.Helper()
	args["format"], args["assist"] = "json", "off"
	var req mcp.CallToolRequest
	req.Params.Name, req.Params.Arguments = "search_symbols", args
	res, err := s.handleSearchSymbols(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(extractTextFromContent(t, res.Content)), &body))
	return body
}

func TestNativeSearchComposesOnlyOptionalContractAndPresentPathFilter(t *testing.T) {
	for _, which := range []string{"required", "optional", "path"} {
		t.Run(which, func(t *testing.T) {
			s, root, read := newRebuildParityServer(t, false)
			s.engine.SetRerank(nil)
			function := paritySearchFunction("src/a.go::Needle", "Needle", "src/a.go")
			contract := &graph.Node{ID: "http::GET::/needle", Kind: graph.KindContract, Language: "contract", Name: "Needle", FilePath: "src/a.go"}
			function = nativeParityNode(s, read, function)
			contract = nativeParityNode(s, read, contract)
			backend := newOrderedBackend()
			backend.put("Needle", function.ID, contract.ID)
			s.engine.SetSearch(backend)
			ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
			args := map[string]any{"query": "Needle"}
			switch which {
			case "required":
				s.contractAnalysisRuntime = &ContractAnalysisRuntime{}
				ctx = context.WithValue(ctx, contractConsumerContextKey{}, &contractConsumerStatus{mode: contractConsumerRequired})
			case "optional":
				ctx = context.WithValue(ctx, contractConsumerContextKey{}, &contractConsumerStatus{mode: contractConsumerOptional})
			case "path":
				args["path"] = "src"
			}
			ids := rebuildRankingIDs(matrixSearchReply(t, s, ctx, args))
			require.Contains(t, ids, function.ID, "an absent core filter cannot suppress a matching function")
			if which == "required" {
				require.Contains(t, ids, contract.ID, "Native required search must not take the selected-runtime exclusion")
			}
			if which == "optional" {
				require.NotContains(t, ids, contract.ID)
			}
		})
	}
}

func TestSelectedSearchComposesOwnershipAndAllRegistryKindExclusions(t *testing.T) {
	s, root, read := newRebuildParityServer(t, false)
	s.contractAnalysisRuntime = &ContractAnalysisRuntime{}
	s.engine.SetRerank(nil)
	fn := paritySearchFunction("src/a.go::Needle", "Needle", "src/a.go")
	bridge := &graph.Node{ID: "bridge::Needle", Kind: graph.KindContractBridge, Language: "contract", Name: "Needle", FilePath: "src/a.go"}
	setting := &graph.Node{ID: "config::Needle", Kind: graph.KindConfigKey, Language: "contract", Name: "Needle", FilePath: "src/a.go"}
	head := publishRebuildRankingSearch(t, []*graph.Node{fn, bridge, setting}, nil, map[string]string{fn.ID: "Needle", bridge.ID: "Needle", setting.ID: "Needle"})
	read.snapshot = head.OpenSnapshotWithPublicationID()
	t.Cleanup(func() { require.NoError(t, read.snapshot.Close()) })
	read.engine = s.engine.WithSnapshotSearch(t.Context(), read.snapshot)
	for _, workspace := range []string{read.checkout.searchWorkspace, "wrong-workspace"} {
		ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()+workspace), root)
		ctx = context.WithValue(ctx, rebuildReadKey{}, read)
		ctx = context.WithValue(ctx, admittedSearchScopeKey{}, admittedSearchScope{root: root, resolved: ResolvedScope{
			Applied: "repo:a", RepoAllow: map[string]bool{"a": true}, WorkspaceID: workspace,
		}})
		reply := matrixSearchReply(t, s, ctx, map[string]any{"query": "Needle"})
		if workspace == read.checkout.searchWorkspace {
			require.Equal(t, []string{"a/" + fn.ID}, rebuildRankingIDs(reply), "a selected raw registry bridge or key must not escape the contract filter")
		} else {
			require.Empty(t, rebuildRankingIDs(reply), "composition must preserve the projected workspace boundary")
		}
	}
}

func TestSelectedSearchRelaxationDropsPathButRetainsCoreScope(t *testing.T) {
	s, root, read := newRebuildParityServer(t, false)
	s.engine.SetRerank(nil)
	fn := paritySearchFunction("src/a.go::Needle", "Needle", "src/a.go")
	head := publishRebuildRankingSearch(t, []*graph.Node{fn}, nil, map[string]string{fn.ID: "Needle"})
	read.snapshot = head.OpenSnapshotWithPublicationID()
	t.Cleanup(func() { require.NoError(t, read.snapshot.Close()) })
	read.engine = s.engine.WithSnapshotSearch(t.Context(), read.snapshot)
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	ctx = context.WithValue(ctx, rebuildReadKey{}, read)
	ctx = context.WithValue(ctx, admittedSearchScopeKey{}, admittedSearchScope{root: root, resolved: ResolvedScope{Applied: "repo:a", RepoAllow: map[string]bool{"a": true}}})
	reply := matrixSearchReply(t, s, ctx, map[string]any{"query": "Needle", "kind": "class", "path": "missing"})
	require.Equal(t, true, reply["filters_relaxed"], "the wrong kind triggers fallback")
	require.Equal(t, []string{"a/" + fn.ID}, rebuildRankingIDs(reply), "fallback must not reuse the narrower path predicate")
}
