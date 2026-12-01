package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/r51order"
	"github.com/zzet/gortex/internal/resolver"
)

func TestR51OrderContractCallReturnTier(t *testing.T) {
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			const route, repo = "http::GET::/item", "r"
			const handler, helper = "r/handler.go::Handle", "r/handler.go::load"
			const first, last = "r/a.go::Item", "r/z.go::Item"
			const handlerSource = "package demo\nfunc Handle() {\n\tresult := load()\n\t_ = result\n}\nfunc load() Item { return Item{} }\n"
			sources := [][2]string{
				{"handler.go", handlerSource},
				{"a.go", "package demo\ntype Item struct { Alpha string }\n"},
				{"z.go", "package demo\ntype Item struct { Zeta int }\n"},
			}
			g := graph.New()
			idx := newTestIndexer(g)
			t.Cleanup(idx.Close)
			root := t.TempDir()
			idx.SetRootPath(root)
			idx.SetRepoPrefix(repo)
			preferred := []*graph.Node{
				{ID: first, Name: "Item", Kind: graph.KindType, RepoPrefix: repo, FilePath: "r/a.go", Language: "go", StartLine: 2, EndLine: 2},
				{ID: last, Name: "Item", Kind: graph.KindType, RepoPrefix: repo, FilePath: "r/z.go", Language: "go", StartLine: 2, EndLine: 2},
			}
			wantID, wantField := first, "Alpha"
			if order == "reverse" {
				slices.Reverse(preferred)
				wantID, wantField = last, "Zeta"
			}
			const losing = "external/fallback.go::Item"
			nodes := append([]*graph.Node{
				{ID: losing, Name: "Item", Kind: graph.KindType, FilePath: "external/fallback.go", Language: "go"},
				{ID: handler, Name: "Handle", Kind: graph.KindFunction, RepoPrefix: repo, FilePath: "r/handler.go", Language: "go", StartLine: 2, EndLine: 5},
				{ID: helper, Name: "load", Kind: graph.KindFunction, RepoPrefix: repo, FilePath: "r/handler.go", Language: "go", StartLine: 6, EndLine: 6,
					Meta: map[string]any{"signature": "func load() Item"}},
			}, preferred...)
			provider := contracts.Contract{ID: route, Type: contracts.ContractHTTP, Role: contracts.RoleProvider,
				SymbolID: handler, FilePath: "r/handler.go", RepoPrefix: repo, Line: 2,
				Meta: map[string]any{"response_expr": "result"}}
			arm := r51order.Arm{Route: "native-shadow-graph/one-shard", Input: r51order.Seed(t, nodes, nil)}
			arm.Input = append(arm.Input, r51order.JSON(t, provider))
			for _, source := range sources {
				require.NoError(t, os.WriteFile(filepath.Join(root, source[0]), []byte(source[1]), 0o600))
				arm.Input = append(arm.Input, r51order.JSON(t, source))
			}
			g.AddBatch(nodes, nil)
			reg := contracts.NewRegistry()
			reg.Add(provider)
			var observedID string
			graph.W3NativeOrder = func(class, event string, key, value any) {
				require.Equal(t, "C3", class)
				require.Equal(t, "type-tier", event)
				require.Equal(t, [2]string{repo, "Item"}, key)
				v := value.(map[string]any)
				require.Equal(t, "preferred", v["tier"])
				require.Empty(t, arm.Order, "one lookup for this full repo/type key")
				for _, n := range v["deciding"].([]*graph.Node) {
					arm.Order = append(arm.Order, n.ID)
				}
				all := v["candidates"].([]*graph.Node)
				require.Len(t, all, 3)
				require.Equal(t, losing, all[0].ID)
				observedID = v["selected"].(string)
				r51order.Record(t, &arm, event, key, value)
			}
			t.Cleanup(func() { graph.W3NativeOrder = nil })
			idx.resolveCallReturnTypes(reg)
			idx.snapshotContractShapes(reg)
			idx.inlineEnvelopeShapes(reg)
			require.Equal(t, []string{preferred[0].ID, preferred[1].ID}, arm.Order)
			require.Equal(t, wantID, observedID)
			rows := reg.ByID(route)
			require.Len(t, rows, 1)
			require.Equal(t, wantID, rows[0].Meta["response_type"])
			shape, ok := rows[0].Meta["response_shape"].(*contracts.Shape)
			require.True(t, ok)
			require.NotNil(t, shape)
			require.Len(t, shape.Fields, 1)
			require.Equal(t, wantField, shape.Fields[0].Name)
			require.Equal(t, shape, g.GetNode(observedID).Meta["shape"])
			arm.After = append(arm.After, r51order.JSON(t, rows[0]))
			for _, n := range nodes {
				arm.After = append(arm.After, r51order.JSON(t, g.GetNode(n.ID)))
			}
			arm.Outcome = []string{rows[0].Meta["response_type"].(string)}
			r51order.Save(t, "call-return-tier", order, arm)
		})
	}
}

// Reuse the packet's stored-fact W3 fixtures. Read the actual direct producer
// events and SQLite outcomes without scheduling another full IndexCtx.
func TestR51OrderStoredMoves(t *testing.T) {
	for _, fixture := range []string{"mybatis-convergence", "mybatis-window", "sql-convergence", "sql-window"} {
		t.Run(fixture, func(t *testing.T) {
			for _, order := range []string{"forward", "reverse"} {
				t.Run(order, func(t *testing.T) { r51StoredMoves(t, fixture, order) })
			}
		})
	}
}

func r51StoredMoves(t *testing.T, fixture, order string) {
	t.Helper()
	nodes, edges, names, from := w3NativeFixture(t, fixture, order)
	arm := r51order.Arm{Route: "native-direct-sqlite/raw-calls", Input: r51order.Seed(t, nodes, edges)}
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "stored-facts.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.AddBatchCheckedContext(t.Context(), nodes, edges))
	wantOrder := make([]string, 0, len(edges))
	for _, e := range edges {
		wantOrder = append(wantOrder, r51order.EdgeKey(t, e))
	}
	access, err := store.R51OrderAccess(t.Context(), "raw-calls", edges, nil)
	require.NoError(t, err)
	r51order.Record(t, &arm, "sqlite-access", "raw-calls", access)
	family, run := "sql-callsite", resolver.ResolveSQLCallsites
	if names[0] == resolver.SynthMyBatis {
		family, run = "mybatis", resolver.ResolveMyBatisCalls
	}
	var moves int
	resolver.W3NativeFrameworkEvent = func(event, key string, value any) {
		require.Equal(t, from, key)
		switch event {
		case family + "-input":
			e := value.(*graph.Edge)
			identity := r51order.EdgeKey(t, e)
			arm.Order = append(arm.Order, identity)
			r51order.Record(t, &arm, event, identity, r51order.EdgeRow(t, e))
		case family + "-move":
			moves++
			move := value.(map[string]any)
			next := move["edge"].(*graph.Edge)
			old := *next
			old.To = move["old_to"].(string)
			r51order.Record(t, &arm, event, r51order.EdgeKey(t, &old), map[string]any{
				"ordinal": moves, "new_key": r51order.EdgeKey(t, next), "row": r51order.EdgeRow(t, next),
			})
		default:
			t.Fatalf("unexpected %s event %q", fixture, event)
		}
	}
	t.Cleanup(func() { resolver.W3NativeFrameworkEvent = nil })
	const windowSize = 5000 // Pinned store_sqlite reindexChunkSize; W3 fixtures offer 5,001 moves.
	window := fixture == "mybatis-window" || fixture == "sql-window"
	wantResolved := 2
	if window {
		wantResolved = windowSize
		require.Len(t, edges, windowSize+1)
	}
	require.Equal(t, wantResolved, run(store))
	require.Equal(t, wantOrder, arm.Order)
	require.Len(t, edges, moves)
	boundary := map[string]string{}
	for _, e := range store.GetOutEdges(from) {
		arm.After = append(arm.After, r51order.EdgeRow(t, e))
		if e.Line == 4 {
			name := e.Meta["fixture_payload"].(string)
			boundary[name] = e.To
			arm.Outcome = append(arm.Outcome, name+" "+r51order.EdgeKey(t, e))
		}
	}
	if !window {
		want := "A"
		if order == "reverse" {
			want = "B"
		}
		require.Equal(t, map[string]string{want: nodes[1].ID}, boundary)
		require.Len(t, arm.After, 1)
	} else {
		orphan := "unresolved::sqlfn::missing"
		if family == "mybatis" {
			orphan = "unresolved::mybatis::demo.Mapper::missing"
		}
		want := map[string]string{"B": orphan}
		if order == "reverse" {
			want["A"] = nodes[1].ID
		}
		require.Equal(t, want, boundary)
		require.Len(t, arm.After, windowSize-1+len(want))
	}
	slices.Sort(arm.Outcome)
	r51order.Save(t, fixture, order, arm)
}
