package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func newRebuildParityServer(t *testing.T, sqlite bool) (*Server, string, *rebuildRead) {
	t.Helper()
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	gitInitWorktreeRepo(t, root)
	s, mi := newWorktreeMCPServer(t, config.RepoEntry{Path: root, Name: "a"})
	// Keep the structural cases independent of process-wide model warmth.
	s.symbolRerankEmbedder = func(bool) embedding.Provider { return nil }
	if sqlite {
		g, err := store_sqlite.Open(filepath.Join(t.TempDir(), "native.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, g.Close()) })
		s.graph, s.engine = g, query.NewEngine(g)
	}
	idx := mi.GetIndexer("a")
	return s, root, &rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a", searchWorkspace: idx.WorkspaceID(), searchProject: idx.ProjectID()}}
}

func paritySearchFunction(id, name, file string) *graph.Node {
	return &graph.Node{ID: id, Name: name, Kind: graph.KindFunction, Language: "go", FilePath: file}
}

func nativeParityNode(s *Server, r *rebuildRead, n *graph.Node) *graph.Node {
	row := *n
	r.projectSearchRowIdentity(&row)
	s.graph.AddNode(&row)
	return &row
}

func rankSignal(t *testing.T, reply map[string]any, id, signal string) float64 {
	t.Helper()
	for _, raw := range reply["rerank"].([]any) {
		row := raw.(map[string]any)
		if row["id"] == id {
			score, _ := row["signals"].(map[string]any)[signal].(float64)
			return score
		}
	}
	t.Fatalf("debug does not include %s: %v", id, rebuildRankingIDs(reply))
	return 0
}

func rebuildSignalCase(t *testing.T) (*Server, string, *store_pebble.Head, string, string) {
	t.Helper()
	s, root, read := newRebuildParityServer(t, false)
	generated := paritySearchFunction("api.pb.go::Generated", "Generated", "api.pb.go")
	peer := paritySearchFunction("api.go::Peer", "Peer", "api.go")
	edges := []*graph.Edge{
		{From: peer.ID, To: generated.ID, Kind: graph.EdgeCalls, FilePath: peer.FilePath, Line: 1, Origin: graph.OriginASTInferred},
		{From: peer.ID, To: generated.ID, Kind: graph.EdgeSimilarTo, Confidence: 0.8},
	}
	const needle = "RankingProbe"
	head := publishRebuildRankingSearch(t, []*graph.Node{generated, peer}, edges, map[string]string{peer.ID: needle, generated.ID: needle})
	for _, n := range []*graph.Node{generated, peer} {
		nativeParityNode(s, read, n)
	}
	for _, edge := range edges {
		row := *edge
		row.From, row.To = "a/"+edge.From, "a/"+edge.To
		if row.FilePath != "" {
			row.FilePath = "a/" + row.FilePath
		}
		s.graph.AddEdge(&row)
	}
	backend := newOrderedBackend()
	backend.put(needle, "a/"+peer.ID, "a/"+generated.ID)
	s.engine.SetSearch(backend)
	return s, root, head, "a/" + generated.ID, "a/" + peer.ID
}

type projectedTextEmbedder struct{ embedding.Provider }

func (projectedTextEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if text == "RankingProbe" || strings.Contains(text, " a/api.pb.go") {
		return []float32{1, 0}, nil
	}
	return []float32{0, 1}, nil
}

func TestRebuildSearchDefaultRankingSignals(t *testing.T) {
	for _, tc := range []struct {
		name, signal string
		want         float64
	}{
		{"proximity", rerank.SignalProximity, 1},
		{"minhash", rerank.SignalMinHash, 0.8},
		{"generated_peer", rerank.SignalPathPenalty, rerank.PathPenaltyGenerated},
		{"frecency", rerank.SignalFeedback, 1},
		{"churn", rerank.SignalChurn, 1},
		{"cochange", rerank.SignalCoChange, 0.75},
		{"semantic_cosine", rerank.SignalSemanticCosine, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, root, head, generated, peer := rebuildSignalCase(t)
			switch tc.name {
			case "frecency":
				s.frecency = &frecencyTracker{now: func() int64 { return 1000 }}
				for range persistence.MaxFrecencyAccesses() {
					s.frecency.Record(generated)
				}
			case "churn":
				s.symHistory.Record(generated, false)
			case "cochange":
				s.storeCoChange(map[string]map[string]float64{"a/api.pb.go": {"a/api.go": 0.75}}, nil)
			case "semantic_cosine":
				s.symbolRerankEmbedder = func(loadedOnly bool) embedding.Provider {
					require.True(t, loadedOnly, "a symbol query must not cold-load an embedder")
					return projectedTextEmbedder{}
				}
			}
			id := generated
			if tc.name == "proximity" {
				id = peer
			}
			compareRebuildRankingReply(t, s, root, head, "RankingProbe", true, func(native, full map[string]any) {
				n := rankSignal(t, native, id, tc.signal)
				if tc.name == "proximity" || tc.name == "frecency" {
					require.Positive(t, n, "Native must exercise %s", tc.signal)
				} else {
					require.Equal(t, tc.want, n, "Native must exercise %s", tc.signal)
				}
				require.Equal(t, n, rankSignal(t, full, id, tc.signal), "Full must preserve %s", tc.signal)
			})
		})
	}
}

func TestRebuildSearchExpansionRescue(t *testing.T) {
	for _, fixture := range []string{"contract", "stored_id_collision", "projected_order"} {
		t.Run(fixture, func(t *testing.T) {
			s, root, read := newRebuildParityServer(t, true)
			anchor := paritySearchFunction("x.go::F", "AuthAnchor", "x.go")
			s.SetSearchConfig(config.SearchConfig{})
			const needle = "auth rescuecontext"
			backend := newOrderedBackend()
			backend.put("auth", nativeParityNode(s, read, anchor).ID)
			s.engine.SetSearch(backend)
			var rescued []*graph.Node
			switch fixture {
			case "contract":
				s.contractAnalysisRuntime = &ContractAnalysisRuntime{}
				rescued = []*graph.Node{{ID: "http::GET::/login", Kind: graph.KindContract, Language: "contract", Name: "login", FilePath: "routes.go"}}
			case "stored_id_collision":
				rescued = []*graph.Node{paritySearchFunction("a/x.go::F", "login", "a/x.go")}
			case "projected_order":
				rescued = []*graph.Node{
					paritySearchFunction("z.go::Login", "login", "z.go"),
					paritySearchFunction("external::go:x::Login", "login", "external::go:x"),
				}
			}
			want := []string{"a/" + anchor.ID}
			for _, n := range rescued {
				want = append(want, nativeParityNode(s, read, n).ID)
			}
			head := publishRebuildRankingSearch(t, append([]*graph.Node{anchor}, rescued...), nil, map[string]string{anchor.ID: needle})
			compareRebuildRankingReply(t, s, root, head, needle, true, func(native, full map[string]any) {
				require.ElementsMatch(t, want, rebuildRankingIDs(native), "Native must use expansion-term rescue")
				require.Equal(t, rebuildRankingIDs(native), rebuildRankingIDs(full), "Full must rescue in Native ID order")
			})
		})
	}
}

func TestRebuildSearchNameOrder(t *testing.T) {
	for _, lane := range []string{"exact", "containing", "substring", "folded", "containing_cutoff"} {
		for _, other := range []string{"unowned", "stdlib"} {
			t.Run(lane+"/"+other, func(t *testing.T) {
				s, root, read := newRebuildParityServer(t, true)
				const needle = "NameOrder"
				name, request := needle, needle
				if lane == "containing" || lane == "containing_cutoff" {
					name = "Left" + needle
				}
				if lane == "folded" {
					request = "name:" + needle
				}
				own := paritySearchFunction("z.go::Tie", name, "z.go")
				otherID, otherFile := "external::go:x::Tie", "external::go:x"
				if other == "stdlib" {
					otherID, otherFile = "stdlib::go:fmt::Tie", ""
				}
				stored := []*graph.Node{own, paritySearchFunction(otherID, name, otherFile)}
				text := map[string]string{}
				backend := newOrderedBackend()
				if lane != "substring" {
					filler := paritySearchFunction("a.go::Sentinel", "Sentinel", "a.go")
					stored = append(stored, filler)
					text[filler.ID] = "irrelevant"
					backend.put("irrelevant", "a/"+filler.ID)
				}
				if lane == "containing_cutoff" {
					request += " kind:function"
					// One FTS anchor survives post-filtering on both sides. The
					// other, unowned hits can fill the store cutoff but are not
					// functions, so this reply has no opaque cursor.
					anchor := paritySearchFunction("anchor.go::Anchor", "Anchor", "anchor.go")
					stored = append(stored, anchor)
					text[anchor.ID] = needle
					backend.put(needle, "a/"+anchor.ID)
					for i := range 200 {
						n := paritySearchFunction(fmt.Sprintf("external::go:z::%04d", i), name, "external::go:z")
						n.Kind = graph.KindType
						stored = append(stored, n)
					}
				}
				for _, n := range stored {
					nativeParityNode(s, read, n)
				}
				s.engine.SetSearch(backend)
				// Order before score must remain observable instead of being
				// hidden by the structural score or diversification.
				s.engine.SetRerank(nil)
				head := publishRebuildRankingSearch(t, stored, nil, text)
				args := map[string]any{"query": request, "assist": "off", "format": "json"}
				if lane == "containing_cutoff" {
					args["cursor"] = encodeCursor(1) // Skip the anchor and bypass the opaque page sequence.
				}
				compareRebuildRankingReplyArgs(t, s, root, head, args, func(native, full map[string]any) {
					require.Contains(t, rebuildRankingIDs(native), "a/"+own.ID)
					require.Equal(t, rebuildRankingIDs(native), rebuildRankingIDs(full), "projected ID order must precede the cutoff")
				})
			})
		}
	}
}

func TestRebuildSearchFeedbackTieMembers(t *testing.T) {
	s, root, read := newRebuildParityServer(t, true)
	const needle = "RecallAnchor"
	anchor := paritySearchFunction("lib.go::Anchor", needle, "lib.go")
	first := paritySearchFunction("first.go::First", "First", "first.go")
	second := paritySearchFunction("second.go::Second", "Second", "second.go")
	for _, n := range []*graph.Node{anchor, first, second} {
		nativeParityNode(s, read, n)
	}
	s.feedback = &feedbackManager{}
	for range 2 {
		require.NoError(t, s.feedback.Record(persistence.FeedbackEntry{Task: needle, Missing: []string{"a/" + first.ID, "a/" + second.ID}}))
	}
	backend := newOrderedBackend()
	backend.put(needle, "a/"+anchor.ID)
	s.engine.SetSearch(backend)
	// Feedback ties are ordered by map iteration. Compare complete members
	// of this tie as a set. All other reply fields stay in the byte check.
	s.engine.SetRerank(nil)
	head := publishRebuildRankingSearch(t, []*graph.Node{anchor, first, second}, nil, map[string]string{anchor.ID: needle})
	compareRebuildRankingReply(t, s, root, head, needle, false, func(native, full map[string]any) {
		for _, reply := range []map[string]any{native, full} {
			ids := rebuildRankingIDs(reply)
			require.Len(t, ids, 3)
			require.Equal(t, "a/"+anchor.ID, ids[0])
			require.ElementsMatch(t, []string{"a/" + first.ID, "a/" + second.ID}, ids[1:])
			rows := reply["results"].([]any)[1:]
			sort.Slice(rows, func(i, j int) bool {
				return rows[i].(map[string]any)["id"].(string) < rows[j].(map[string]any)["id"].(string)
			})
		}
	})
}

func TestRebuildSearchCentralityCacheScope(t *testing.T) {
	f, _ := newAdjacencyMemoFixture(t)
	ctx, view := adjacencyMemoView(t, f)
	ids := adjacencyMemoCandidates(t, view)
	head := publishRebuildRankingSearch(t, []*graph.Node{paritySearchFunction("lib.go::Anchor", "Anchor", "lib.go")}, nil, nil)
	snap := head.OpenSnapshotWithPublicationID()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	for _, selected := range []bool{false, true} {
		t.Run(fmt.Sprint(selected), func(t *testing.T) {
			read := &rebuildRead{snapshot: snap}
			if selected {
				read.checkout.searchPrefix = "a"
			}
			ctx := context.WithValue(ctx, rebuildReadKey{}, read)
			var timing rerank.CentralityTiming
			result := f.srv.boundedCentralityForRequestObserved(ctx, ids[:1], ids, func(work rerank.CentralityTiming) { timing = work })
			if selected {
				require.Zero(t, timing.MemoCalls, "selected search must bypass the routed adjacency memo")
				require.Empty(t, result.Scores, "the leased snapshot contains none of the routed IDs")
				require.Equal(t, pprCacheScope{}, boundedCentralityScope(ctx, ids), "selected search must bypass the Native walk cache")
			} else {
				require.Equal(t, 1, timing.MemoCalls, "non-search reads retain their routed adjacency memo")
				require.NotEmpty(t, result.Scores)
				require.NotEqual(t, pprCacheScope{}, boundedCentralityScope(ctx, ids), "non-search reads retain the Native walk cache")
			}
		})
	}
}
