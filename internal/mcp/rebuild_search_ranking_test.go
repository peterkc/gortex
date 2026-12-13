package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/search/rerank"
)

func publishRebuildRankingSearch(t *testing.T, nodes []*graph.Node, edges []*graph.Edge, text map[string]string) *store_pebble.Head {
	t.Helper()
	ctx := t.Context()
	head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), rebuildTestIncarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	worker, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	require.NoError(t, worker.AddParsedFile("", store_pebble.ParseFacts{
		EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: "lib.go", NodeCount: len(nodes)}, Nodes: nodes, Edges: edges,
	}))
	publish := func(stage store_pebble.StageTables, err error) store_pebble.StageTables {
		t.Helper()
		require.NoError(t, err)
		_, err = head.PublishStage(ctx, stage)
		require.NoError(t, err)
		return stage
	}
	manifest := publish(store_pebble.PrepareManifest(ctx, t.TempDir(), []store_pebble.ManifestFile{{Path: "lib.go", Kind: 'f', Language: "go"}}, store_pebble.Witness{
		Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile,
	}, rebuildTestIncarnation))
	files, err := worker.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, manifest.Incarnation)
	require.NoError(t, err)
	base, err := worker.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	publish(files, nil)
	require.NoError(t, worker.CheckRebuildIsolationCoverage(nil))
	relations := publish(worker.PrepareRelations(ctx, t.TempDir(), base, nil))
	derived := publish(store_pebble.PrepareDeferredDerived(t.TempDir(), relations))
	publish(worker.PrepareSearch(ctx, t.TempDir(), derived.Witness, derived.Incarnation, func(n *graph.Node) (string, bool) {
		terms, ok := text[n.ID]
		return terms, ok
	}))
	return head
}

func compareRebuildRankingReply(t *testing.T, s *Server, root string, head *store_pebble.Head, needle string, debug bool, check func(map[string]any, map[string]any)) {
	t.Helper()
	compareRebuildRankingReplyArgs(t, s, root, head, map[string]any{"query": needle, "assist": "off", "format": "json", "debug": debug}, check)
}

func compareRebuildRankingReplyArgs(t *testing.T, s *Server, root string, head *store_pebble.Head, args map[string]any, check func(map[string]any, map[string]any)) {
	t.Helper()
	ctx := WithSessionCWD(WithSessionID(t.Context(), t.Name()), root)
	_, _, prefix, ok := s.multiIndexer.ScopeForCWD(root)
	require.True(t, ok)
	catalogStore, err := store_sqlite.Open(filepath.Join(t.TempDir(), "routes.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalogStore.Close()) })
	seedViewCatalog(t, catalogStore, "ranking", root, t.TempDir())
	base, found, err := catalogStore.Catalog().GetDedicatedGraph(t.Context(), "ranking")
	require.NoError(t, err)
	require.True(t, found)
	base.RepoPrefix = prefix
	require.NoError(t, catalogStore.Catalog().UpsertDedicatedGraph(t.Context(), base))
	s.SetMaterializer(&graphview.Materializer{Store: catalogStore, Catalog: catalogStore.Catalog()})
	args["repo"] = prefix
	call := func() map[string]any {
		t.Helper()
		frame := callToolFrame(t, s, ctx, "search_symbols", args)
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(rebuildWireText(t, frame, false)), &result))
		return result
	}
	s.pinRebuildSearch = nil
	native := call()
	require.NotContains(t, native, "freshness")
	require.NotContains(t, native, "index")
	s.isRebuildSearchSelected = func(cwd string) bool { return cwd == root }
	s.pinRebuildSearch = func(context.Context, string) (RebuildSnapshotPin, error) {
		return (RebuildSnapshotPin{CheckoutRoot: root, Snapshot: head.OpenSnapshotWithPublicationID()}).WithPilotAdmission(), nil
	}
	full := call()
	snap := head.OpenSnapshotWithPublicationID()
	_, headID, err := snap.PublicationWithID()
	require.NoError(t, snap.Close())
	require.NoError(t, err)
	require.NotEmpty(t, headID)
	require.Equal(t, map[string]any{"head_id": hex.EncodeToString(headID[:]), "stage": "search", "pending": []any{}}, full["freshness"])
	require.Equal(t, map[string]any{"profile": "full"}, full["index"])
	delete(full, "freshness")
	delete(full, "index")
	check(native, full)
	nativeBytes, err := json.Marshal(native)
	require.NoError(t, err)
	fullBytes, err := json.Marshal(full)
	require.NoError(t, err)
	require.Equal(t, string(nativeBytes), string(fullBytes), "Full must return the same bytes as Native")
}

func TestRebuildSearchLearnedCandidateParity(t *testing.T) {
	for _, channel := range []string{"combo", "feedback"} {
		t.Run(channel, func(t *testing.T) {
			root := pathkey.CanonicalExistingRoot(t.TempDir())
			other := pathkey.CanonicalExistingRoot(t.TempDir())
			gitInitWorktreeRepo(t, root)
			gitInitWorktreeRepo(t, other)
			s, mi := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a"}, config.RepoEntry{Path: other, Name: "b"})
			// Learned injection does not depend on process-wide model warmth.
			s.symbolRerankEmbedder = func(bool) embedding.Provider { return nil }
			s.contractAnalysisRuntime = &ContractAnalysisRuntime{} // The optional consumer does not consult the runtime for this search.
			const needle = "RecallAnchor"
			anchor := &graph.Node{ID: "lib.go::RecallAnchor", Name: needle, Kind: graph.KindFunction, FilePath: "lib.go", Language: "go"}
			learned := &graph.Node{ID: "lib.go::Learned", Name: "Learned", Kind: graph.KindFunction, FilePath: "lib.go", Language: "go"}
			contract := &graph.Node{ID: "http::GET::/learned", Kind: graph.KindContract, FilePath: "lib.go", Language: "contract", Name: "LearnedRoute"}
			cfg := &graph.Node{ID: "cfg::env::PORT", Kind: graph.KindConfigKey, FilePath: "lib.go", Language: "go", Name: "PORT"}
			hidden := &graph.Node{ID: "module::go:example.invalid/learned", Kind: graph.KindModule, Language: "go", Name: "example.invalid/learned"}
			foreign := &graph.Node{ID: "b/lib.go::Learned", Kind: graph.KindFunction, FilePath: "b/lib.go", RepoPrefix: "b", WorkspaceID: "b", ProjectID: "b", Language: "go", Name: "ForeignLearned"}
			head := publishRebuildRankingSearch(t, []*graph.Node{anchor, learned, contract, cfg, hidden}, nil, map[string]string{anchor.ID: needle})
			idx := mi.GetIndexer("a")
			for _, n := range []*graph.Node{anchor, learned, contract, cfg, hidden} {
				row := *n
				if n.FilePath != "" {
					if n != contract {
						row.ID = "a/" + n.ID
					}
					row.FilePath, row.RepoPrefix, row.WorkspaceID, row.ProjectID = "a/"+n.FilePath, "a", idx.WorkspaceID(), idx.ProjectID()
				}
				s.graph.AddNode(&row)
			}
			s.graph.AddNode(foreign)
			backend := newOrderedBackend()
			backend.put(needle, "a/"+anchor.ID)
			s.engine.SetSearch(backend)
			for _, tc := range []struct {
				name, id      string
				nativeInjects bool
			}{
				{"owned", "a/" + learned.ID, true},
				{"canonical_contract", contract.ID, true},
				{"config_key", "a/" + cfg.ID, true},
				{"pathless_global", hidden.ID, true},
				{"other_repo", foreign.ID, false},
				{"worktree", "a@feature/" + learned.ID, false},
				{"stored_key", learned.ID, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s.combo, s.feedback = nil, nil
					if channel == "combo" {
						s.combo = &comboManager{now: func() int64 { return 1000 }}
						for range 4 {
							s.combo.Record(needle, tc.id)
						}
					} else {
						s.feedback = &feedbackManager{}
						for range 3 {
							require.NoError(t, s.feedback.Record(persistence.FeedbackEntry{Task: needle, Missing: []string{tc.id}}))
						}
					}
					compareRebuildRankingReply(t, s, root, head, needle, true, func(native, _ map[string]any) {
						want := []string{"a/" + anchor.ID}
						if tc.nativeInjects {
							want = append(want, tc.id)
						}
						require.ElementsMatch(t, want, rebuildRankingIDs(native))
					})
				})
			}
		})
	}
}

func rebuildRankingIDs(reply map[string]any) []string {
	var ids []string
	for _, row := range reply["results"].([]any) {
		ids = append(ids, row.(map[string]any)["id"].(string))
	}
	return ids
}

func TestRebuildSearchRerankProjectedRows(t *testing.T) {
	for _, tc := range []struct {
		caseName, prefix, signal string
		value                    float64
	}{
		{"locality", "a", rerank.SignalCommunity, 0.7},
		{"path_penalty", "examples", rerank.SignalPathPenalty, rerank.PathPenaltyExamples},
	} {
		t.Run(tc.caseName, func(t *testing.T) {
			root := pathkey.CanonicalExistingRoot(t.TempDir())
			gitInitWorktreeRepo(t, root)
			s, mi := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: tc.prefix})
			const needle = "OrderingProbe"
			owned := &graph.Node{ID: "lib.go::Owned", Name: "OrderingProbeOwned", Kind: graph.KindFunction, FilePath: "lib.go", Language: "go"}
			external := &graph.Node{ID: "external-call::dep::example.invalid/Ranking", Name: needle, Kind: graph.KindFunction, FilePath: "external-call::dep:example.invalid/Ranking", Language: "go"}
			edge := &graph.Edge{From: owned.ID, To: external.ID, Kind: graph.EdgeCalls, FilePath: owned.FilePath, Origin: graph.OriginASTInferred, Line: 1}
			head := publishRebuildRankingSearch(t, []*graph.Node{owned, external}, []*graph.Edge{edge}, map[string]string{owned.ID: needle, external.ID: needle})
			idx := mi.GetIndexer(tc.prefix)
			nativeOwned := *owned
			nativeOwned.ID = tc.prefix + "/" + owned.ID
			nativeOwned.FilePath, nativeOwned.RepoPrefix = tc.prefix+"/"+owned.FilePath, tc.prefix
			nativeOwned.WorkspaceID, nativeOwned.ProjectID = idx.WorkspaceID(), idx.ProjectID()
			s.graph.AddNode(&nativeOwned)
			s.graph.AddNode(external)
			nativeEdge := *edge
			nativeEdge.From, nativeEdge.FilePath = nativeOwned.ID, nativeOwned.FilePath
			s.graph.AddEdge(&nativeEdge)
			backend := newOrderedBackend()
			backend.put(needle, external.ID, nativeOwned.ID)
			s.engine.SetSearch(backend)
			weights := map[string]float64{rerank.SignalBM25: 1, rerank.SignalFanOut: 0.001}
			s.engine.SetRerank(rerank.New([]rerank.Signal{rerank.BM25Signal{}, rerank.CommunitySignal{}, rerank.PathPenaltySignal{}, rerank.FanOutSignal{}}, weights))
			if tc.signal == rerank.SignalCommunity {
				// The exact-name hit has the initial rank advantage, even
				// against an owned row from the supplementary name lane.
				s.engine.Rerank().SetWeight(tc.signal, 4)
			} else {
				s.engine.Rerank().SetWeight(tc.signal, 1)
			}
			compareRebuildRankingReply(t, s, root, head, needle, true, func(native, full map[string]any) {
				wantOrder := []string{nativeOwned.ID, external.ID}
				if tc.signal == rerank.SignalPathPenalty {
					wantOrder = []string{external.ID, nativeOwned.ID}
				}
				require.Equal(t, wantOrder, rebuildRankingIDs(native))
				if tc.signal == rerank.SignalCommunity {
					require.Equal(t, wantOrder, rebuildRankingIDs(full), "project locality must break the ordering")
				}
				for _, reply := range []map[string]any{native, full} {
					rows, ok := reply["rerank"].([]any)
					require.True(t, ok, "%v", reply)
					require.Len(t, rows, 2)
					for i, raw := range rows {
						rank := raw.(map[string]any)
						require.Equal(t, wantOrder[i], rank["id"], "debug rows use the same, exactly once-prefixed IDs as results")
						if rank["id"] == nativeOwned.ID {
							signals := rank["signals"].(map[string]any)
							require.Equal(t, tc.value, signals[tc.signal])
							require.Equal(t, float64(1), signals[rerank.SignalFanOut], "projected rows still read stored edges")
						}
					}
				}
			})
		})
	}
}
