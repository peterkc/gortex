// W3 supported K3 queries. Disposable native test overlay only.
package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Query the live store, not the captured primary rows. The caller selects the
// cohort from the actual cut; offline it must match the independent registry.
func w3K3NativeQueries(ctx context.Context, g graph.Store, cohort map[string]string, emit func(string, string, any)) error {
	var stats graph.GraphStats
	if s, direct := g.(*store_sqlite.Store); direct {
		var err error
		if stats, err = s.StatsContext(ctx); err != nil {
			return err
		}
		if err := s.W3K3Integrity(ctx); err != nil {
			return err
		}
		emit("sqlite-integrity", "", "ok")
	} else {
		stats = g.Stats()
	}
	paths := make(map[string]bool)
	for id, path := range cohort {
		paths[path] = true
		emit("point", id, g.GetNode(id))
		emit("name", id, g.FindNodesByName(id))
		for _, side := range []struct {
			name string
			rows []*graph.Edge
		}{{"in", g.GetInEdges(id)}, {"out", g.GetOutEdges(id)}} {
			edges := make([]any, 0, len(side.rows))
			for _, edge := range side.rows {
				edges = append(edges, []any{w3NativeEdgeKey(edge), w3NativeEdgeValue(edge)})
			}
			emit(side.name, id, edges)
		}
	}
	for path := range paths {
		emit("file", path, g.GetFileNodes(path))
	}
	emit("repo-language", "", g.GetRepoNodesByLanguage("", "contract"))
	emit("stats", "", stats)
	emit("missing", "w3-k3-negative::never-admitted", g.GetNode("w3-k3-negative::never-admitted"))
	emit("complete", "", map[string]int{"ids": len(cohort), "paths": len(paths)})
	return nil
}

func TestW3K3SupportedNativeQueries(t *testing.T) {
	for _, route := range []string{"shadow", "direct"} {
		t.Run(route, func(t *testing.T) {
			var g graph.Store = graph.New()
			if route == "direct" {
				s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "native.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				g = s
			}
			const id = "http::GET::/x"
			node := &graph.Node{ID: id, Kind: graph.KindContract, Name: id, FilePath: "routes.go", Language: "contract"}
			owner := &graph.Node{ID: "routes.go::Route", Kind: graph.KindFunction, Name: "Route", FilePath: "routes.go", Language: "go"}
			g.AddBatch([]*graph.Node{node, owner}, []*graph.Edge{{From: owner.ID, To: id, Kind: graph.EdgeProvides, FilePath: "routes.go", Line: 2}})
			got := make(map[[2]string]any)
			require.NoError(t, w3K3NativeQueries(t.Context(), g, map[string]string{id: "routes.go"}, func(tag, key string, v any) {
				k := [2]string{tag, key}
				require.NotContains(t, got, k)
				got[k] = v
			}))
			if route == "direct" {
				require.Equal(t, "ok", got[[2]string{"sqlite-integrity", ""}])
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				require.ErrorIs(t, w3K3NativeQueries(ctx, g, nil, func(string, string, any) {
					t.Fatal("canceled SQLite observation emitted a row")
				}), context.Canceled)
			} else {
				require.NotContains(t, got, [2]string{"sqlite-integrity", ""})
			}
			require.Equal(t, node.ID, got[[2]string{"point", id}].(*graph.Node).ID)
			require.Len(t, got[[2]string{"name", id}], 1)
			require.Len(t, got[[2]string{"file", "routes.go"}], 2)
			require.Len(t, got[[2]string{"in", id}], 1)
			require.Empty(t, got[[2]string{"out", id}])
			require.Len(t, got[[2]string{"repo-language", ""}], 1)
			require.Nil(t, got[[2]string{"missing", "w3-k3-negative::never-admitted"}])
			require.Equal(t, 2, got[[2]string{"stats", ""}].(graph.GraphStats).TotalNodes)
			require.Equal(t, map[string]int{"ids": 1, "paths": 1}, got[[2]string{"complete", ""}])
		})
	}
}
