package mcp

import (
	"context"
	"database/sql"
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
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
	"github.com/zzet/gortex/internal/viewmetrics"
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

func TestRebuildSearchSubstringIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, query, want string
		node              *graph.Node
	}{
		{"projected_source_id", "a/lib", "a/lib.go::Run", paritySearchFunction("lib.go::Run", "Run", "lib.go")},
		{"stdlib_module", "fmt", "a::module::go:fmt", &graph.Node{ID: "module::go:fmt", Name: "fmt", Kind: graph.KindModule, Language: "go", Meta: map[string]any{"role": "stdlib"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, root, read := newRebuildParityServer(t, true)
			s.engine.SetSearch(newOrderedBackend())
			nativeParityNode(s, read, tc.node)
			head := publishRebuildRankingSearch(t, []*graph.Node{tc.node}, nil, nil)
			compareRebuildRankingReply(t, s, root, head, tc.query, true, func(native, full map[string]any) {
				require.Equal(t, []string{tc.want}, rebuildRankingIDs(native), "fixture must exercise Native substring matching")
				require.Equal(t, []string{tc.want}, rebuildRankingIDs(full), "Full substring matching must use Native identity and scope")
				require.NotContains(t, full, "decomposed", "the substring lane must find the match without leaf rescue")
			})
		})
	}
}

func TestRebuildSearchContainingStopKeepsLaterWinner(t *testing.T) {
	s, root, read := newRebuildParityServer(t, true)
	const needle = "WinningName"
	anchor := paritySearchFunction("anchor.go::Anchor", "Anchor", "anchor.go")
	winner := paritySearchFunction("z.go::Winner", "Left"+needle, "z.go")
	stored := []*graph.Node{anchor, winner}
	for i := range 300 {
		n := paritySearchFunction(fmt.Sprintf("stdlib::go:fmt::%03d", i), "Left"+needle, "")
		n.Language = "other" // Fills the containing-name cutoff, but not the wire page.
		stored = append(stored, n)
	}
	// This later canonical spelling cannot enter the projected heap.
	tail := paritySearchFunction("zzzz::Tail", "Left"+needle, "external::go:tail")
	tail.Language = "other"
	stored = append(stored, tail)
	for _, n := range stored {
		nativeParityNode(s, read, n)
	}
	backend := newOrderedBackend()
	backend.put(needle, "a/"+anchor.ID)
	s.engine.SetSearch(backend)
	s.engine.SetRerank(nil)
	head := publishRebuildRankingSearch(t, stored, nil, map[string]string{anchor.ID: needle})
	args := map[string]any{"query": needle + " lang:go", "assist": "off", "format": "json", "cursor": encodeCursor(1)}
	compareRebuildRankingReplyArgs(t, s, root, head, args, func(native, full map[string]any) {
		want := "a/" + winner.ID
		require.Contains(t, rebuildRankingIDs(native), want)
		require.NotEmpty(t, full["results"], "the stop must not lose the later winner from the wire page")
		require.Contains(t, rebuildRankingIDs(full), want, "the stop must not lose a later stored ID that wins in Native order")
	})
	snap := head.OpenSnapshotWithPublicationID()
	t.Cleanup(func() { require.NoError(t, snap.Close()) })
	sawTail := false
	hits, err := snap.FindNodesByNameContainingFilteredContext(t.Context(), needle, 1, graph.NameSearchFilter{
		ProjectedID: func(n *graph.Node) string {
			row := *n
			read.projectSearchRowIdentity(&row)
			return row.ID
		},
		ProjectedIDLowerBound: read.searchProjectedIDLowerBound,
		Accept: func(n *graph.Node) bool {
			sawTail = sawTail || n.ID == tail.ID
			return true
		},
	})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, winner.ID, hits[0].ID, "the bound must admit the late winner")
	require.False(t, sawTail, "the production bound must stop before accepting the dominated tail")
}

type rebuildLearnedLookupFailure struct {
	graph.Store
	closed *store_sqlite.Store
	id     string
	reads  int
}

func (r *rebuildLearnedLookupFailure) GetNode(id string) *graph.Node {
	if id == r.id {
		r.reads++
		return r.closed.GetNode(id)
	}
	return r.Store.GetNode(id)
}

func TestRebuildSearchLearnedSlots(t *testing.T) {
	for _, scenario := range []string{"present", "absent", "read_error"} {
		for _, home := range []string{"b", "a@feature"} {
			t.Run(home+"/"+scenario, func(t *testing.T) {
				exists := scenario == "present"
				s, root, read := newRebuildParityServer(t, true)
				const needle = "RecallAnchor"
				anchor := paritySearchFunction("lib.go::Anchor", needle, "lib.go")
				learned := []*graph.Node{paritySearchFunction("lib.go::First", "First", "lib.go"), paritySearchFunction("lib.go::Second", "Second", "lib.go"), paritySearchFunction("lib.go::Third", "Third", "lib.go")}
				outside := paritySearchFunction(home+"/lib.go::First", "Foreign", home+"/lib.go")
				outside.RepoPrefix = home
				if exists {
					s.graph.AddNode(outside)
				}
				var broken *rebuildLearnedLookupFailure
				if scenario == "read_error" {
					closed, err := store_sqlite.Open(filepath.Join(t.TempDir(), "closed.sqlite"))
					require.NoError(t, err)
					closed.AddNode(outside)
					require.NotNil(t, closed.GetNode(outside.ID))
					require.NoError(t, closed.Close())
					broken = &rebuildLearnedLookupFailure{Store: s.graph, closed: closed, id: outside.ID}
					s.graph = broken
				}
				s.combo = &comboManager{now: func() int64 { return 1000 }}
				for range 15 {
					s.combo.Record(needle, outside.ID)
				}
				backend := newOrderedBackend()
				backend.put(needle, nativeParityNode(s, read, anchor).ID)
				s.engine.SetSearch(backend)
				want := []string{"a/" + anchor.ID}
				for i, n := range learned {
					id := nativeParityNode(s, read, n).ID
					for range 6 - i {
						s.combo.Record(needle, id)
					}
					if !exists || i < 2 {
						want = append(want, id)
					}
				}
				head := publishRebuildRankingSearch(t, append([]*graph.Node{anchor}, learned...), nil, map[string]string{anchor.ID: needle})
				compareRebuildRankingReply(t, s, root, head, needle, true, func(native, full map[string]any) {
					require.ElementsMatch(t, want, rebuildRankingIDs(native), "Native uses the slot iff the lookup succeeded")
					require.ElementsMatch(t, want, rebuildRankingIDs(full), "Full counts but never supplies a row from Native")
				})
				if broken != nil {
					require.Equal(t, 2, broken.reads, "both arms must encounter the failed Native lookup")
				}
			})
		}
	}
}

type rebuildVectorBackend struct {
	*orderedBackend
	embedder embedding.Provider
}

func (b rebuildVectorBackend) Embedder() embedding.Provider { return b.embedder }

func TestRebuildSearchCosineRefinesNativeVectors(t *testing.T) {
	for _, scenario := range []string{"refine", "identifier_skip", "no_provider", "read_error"} {
		t.Run(scenario, func(t *testing.T) {
			s, root, read := newRebuildParityServer(t, true)
			store := s.graph.(*store_sqlite.Store)
			const needle = "RankingProbe"
			first := paritySearchFunction("a.go::First", "First", "a.go")
			second := paritySearchFunction("z.go::Second", "Second", "z.go")
			a, z := nativeParityNode(s, read, first).ID, nativeParityNode(s, read, second).ID
			require.NoError(t, store.UpsertEmbedding(a, []float32{0, 1}))
			require.NoError(t, store.UpsertEmbedding(z, []float32{1, 0}))
			backend := rebuildVectorBackend{orderedBackend: newOrderedBackend(), embedder: projectedTextEmbedder{}}
			backend.put(needle, a, z)
			if scenario == "no_provider" {
				backend.embedder = nil
			}
			s.engine.SetSearch(backend)
			s.engine.SetRerank(rerank.New([]rerank.Signal{rerank.BM25Signal{}}, map[string]float64{rerank.SignalBM25: 1}))
			head := publishRebuildRankingSearch(t, []*graph.Node{first, second}, nil, map[string]string{first.ID: needle, second.ID: needle})
			args := map[string]any{"query": needle, "query_class": "concept", "assist": "off", "format": "json", "debug": true}
			if scenario == "identifier_skip" {
				args["query_class"] = "symbol"
			}
			if scenario == "read_error" {
				db, err := sql.Open("sqlite", store.Path())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				_, err = db.ExecContext(t.Context(), "DROP TABLE vectors")
				require.NoError(t, err)
				require.Empty(t, store.GetEmbeddings([]string{a, z}), "SQLite must omit failed reads")
			}
			want := []string{a, z}
			if scenario == "refine" {
				want = []string{z, a}
			}
			compareRebuildRankingReplyArgs(t, s, root, head, args, func(native, full map[string]any) {
				require.Equal(t, want, rebuildRankingIDs(native), "Native cosine refinement or skip")
				require.Equal(t, want, rebuildRankingIDs(full), "Full must retain Native cosine refinement or skip")
			})
		})
	}
}

func TestRebuildSearchNativeAnalysisMetrics(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%v", busy), func(t *testing.T) {
			s, root, read := newRebuildParityServer(t, true)
			store := s.graph.(*store_sqlite.Store)
			s.indexer = indexer.New(store, parser.NewRegistry(), config.Default().Index, s.logger)
			t.Cleanup(s.DrainBackground)
			const needle = "RankingProbe"
			first := paritySearchFunction("a.go::First", "First", "a.go")
			second := paritySearchFunction("z.go::Second", "Second", "z.go")
			a, z := nativeParityNode(s, read, first).ID, nativeParityNode(s, read, second).ID
			storedEdge := &graph.Edge{From: first.ID, To: second.ID, Kind: graph.EdgeCalls, FilePath: first.FilePath, Origin: graph.OriginASTInferred, Line: 1}
			nativeEdge := *storedEdge
			nativeEdge.From, nativeEdge.To, nativeEdge.FilePath = a, z, "a/"+first.FilePath
			store.AddEdge(&nativeEdge)
			s.RunAnalysis()
			_, _, active := s.activeAnalysisQueryForAnswer()
			require.True(t, active, "fixture must publish a Native analysis generation")
			require.NotEmpty(t, s.rerankAnalysisMetrics([]string{a, z}))
			backend := newOrderedBackend()
			backend.put(needle, a, z)
			s.engine.SetSearch(backend)
			head := publishRebuildRankingSearch(t, []*graph.Node{first, second}, []*graph.Edge{storedEdge}, map[string]string{first.ID: needle, second.ID: needle})
			before := viewmetrics.Read().Counters[viewmetrics.SearchRerankAnalysisSkippedBusyTotal]
			if busy {
				writer, _ := s.analysisGenerationBackends()
				unlock := holdAnalysisStoreWriter(t, writer)
				defer unlock()
			}
			compareRebuildRankingReply(t, s, root, head, needle, true, func(native, full map[string]any) {
				n := rankSignal(t, native, z, rerank.SignalHITS)
				if busy {
					require.Zero(t, n, "Native discards a busy metrics batch")
				} else {
					require.Positive(t, n, "Native must use the persisted HITS metric")
				}
				require.Equal(t, n, rankSignal(t, full, z, rerank.SignalHITS), "Full must preserve the Native metric")
			})
			if busy {
				require.Equal(t, before+4, viewmetrics.Read().Counters[viewmetrics.SearchRerankAnalysisSkippedBusyTotal], "both arms must encounter the busy read")
			}
		})
	}
}

// The rebuilt reader orders equal final scores by ascending canonical
// node ID. The regular route breaks such ties on text rank first, and
// keeps that order. Both orders are checked exactly; the rest of the
// reply is compared byte for byte after sorting the tie group.
func TestRebuildSearchCanonicalScoreTie(t *testing.T) {
	s, root, read := newRebuildParityServer(t, true)
	const needle = "RankingProbe"
	first := paritySearchFunction("z.go::Owned", "Left"+needle, "z.go")
	second := paritySearchFunction("external::go:fmt::External", "External", "external::go:fmt")
	a, z := nativeParityNode(s, read, first).ID, nativeParityNode(s, read, second).ID
	require.Less(t, second.ID, first.ID, "stored ID order must differ from the reply order")
	backend := newOrderedBackend()
	backend.put(needle, z)
	s.engine.SetSearch(backend)
	s.engine.SetRerank(rerank.New([]rerank.Signal{rerank.FanOutSignal{}}, map[string]float64{rerank.SignalFanOut: 1}))
	head := publishRebuildRankingSearch(t, []*graph.Node{first, second}, nil, map[string]string{second.ID: needle})
	compareRebuildRankingReply(t, s, root, head, needle, true, func(native, full map[string]any) {
		want := []string{a, z}
		require.Equal(t, want, rebuildRankingIDs(full), "Full breaks score ties by projected ID, not text rank or stored ID")
		require.Equal(t, []string{z, a}, rebuildRankingIDs(native), "the regular route keeps its text-rank tie order")
		for _, reply := range []map[string]any{native, full} {
			ranks := reply["rerank"].([]any)
			require.Len(t, ranks, 2)
			require.Equal(t, ranks[0].(map[string]any)["score"], ranks[1].(map[string]any)["score"], "both rows actually tie")
		}
		for _, key := range []string{"results", "rerank"} {
			rows := native[key].([]any)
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

func TestRebuildSearchPathQualifiedNameSurvivesCandidateLimit(t *testing.T) {
	s, root, read := newRebuildParityServer(t, true)
	const name = "ScopedName"
	winner := paritySearchFunction("z/in.go::ScopedName", name, "z/in.go")
	stored := []*graph.Node{winner}
	for i := range 200 {
		path := fmt.Sprintf("a/%03d.go", i)
		stored = append(stored, paritySearchFunction(path+"::ScopedName", name, path))
	}
	for _, n := range stored {
		nativeParityNode(s, read, n)
	}
	s.engine.SetSearch(newOrderedBackend())
	head := publishRebuildRankingSearch(t, stored, nil, nil)
	args := map[string]any{"query": "name:" + name, "path": "z", "limit": 1, "assist": "off", "format": "json"}
	compareRebuildRankingReplyArgs(t, s, root, head, args, func(native, full map[string]any) {
		want := []string{"a/" + winner.ID}
		require.Equal(t, want, rebuildRankingIDs(native))
		require.Equal(t, want, rebuildRankingIDs(full), "out-of-path names must not exhaust the candidate limit")
	})
}

func TestRebuildSearchOffsetKeepsProjectedAbsolutePath(t *testing.T) {
	s, root, read := newRebuildParityServer(t, true)
	const name = "PathProbe"
	first := paritySearchFunction("lib.go::First", name, "lib.go")
	second := paritySearchFunction("lib.go::Second", name, "lib.go")
	stored := []*graph.Node{first, second}
	for _, n := range stored {
		nativeParityNode(s, read, n)
	}
	backend := newOrderedBackend()
	backend.put(name, "a/"+first.ID, "a/"+second.ID)
	s.engine.SetSearch(backend)
	head := publishRebuildRankingSearch(t, stored, nil, map[string]string{first.ID: name, second.ID: name})
	args := map[string]any{"query": name, "cursor": encodeCursor(1), "limit": 1, "assist": "off", "format": "json"}
	compareRebuildRankingReplyArgs(t, s, root, head, args, func(_, full map[string]any) {
		rows, ok := full["results"].([]any)
		require.True(t, ok)
		require.Len(t, rows, 1)
		require.Equal(t, filepath.Join(root, "lib.go"), rows[0].(map[string]any)["absolute_file_path"])
	})
}
