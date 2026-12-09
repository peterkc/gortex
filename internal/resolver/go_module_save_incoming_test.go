package resolver

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const parkedGoPackage = "external-call::dep::example.test/m/p"

type goModuleSaveReadCounter struct {
	graph.Store
	rows int
}

func (s *goModuleSaveReadCounter) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	rows := s.Store.GetInEdgesByNodeIDs(ids)
	s.countRows(ids, rows, false)
	return rows
}

func (s *goModuleSaveReadCounter) GetInEdgesByNodeIDsWithMetaContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	rows, more, err := s.Store.(interface {
		GetInEdgesByNodeIDsWithMetaContext(context.Context, []string, int) (map[string][]*graph.Edge, bool, error)
	}).GetInEdgesByNodeIDsWithMetaContext(ctx, ids, limit)
	s.countRows(ids, rows, more)
	return rows, more, err
}

func (s *goModuleSaveReadCounter) countRows(ids []string, rows map[string][]*graph.Edge, more bool) {
	if !slices.Contains(ids, parkedGoPackage) {
		return
	}
	for _, batch := range rows {
		s.rows += len(batch)
	}
	if more {
		s.rows++ // Include the proof of one extra row (outside the returned batch).
	}
}

func TestGoModuleSaveIncomingReadRefusesMissingCapability(t *testing.T) {
	for _, backend := range []string{"wrapped_memory", "delta_writer"} {
		t.Run(backend, func(t *testing.T) {
			base := graph.New()
			provider := &graph.Node{ID: "repo/p/a.go::F", Name: "F", FilePath: "repo/p/a.go", Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"}
			caller := &graph.Node{ID: "repo/q/use.go::Use", Name: "Use", FilePath: "repo/q/use.go", Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"}
			const member = "dep::example.test/m/p::F"
			base.AddBatch([]*graph.Node{provider, caller}, []*graph.Edge{{
				From: caller.ID, To: parkedGoPackage, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 1,
				Meta: map[string]any{"go_extern_target": member},
			}})
			counter := &goModuleSaveReadCounter{Store: base}
			// Hide the optional method but keep the ordinary read available to detect a fallback.
			var g graph.Store = struct{ graph.Store }{counter}
			if backend == "delta_writer" {
				g = graph.NewDeltaWriter(counter, nil)
			}
			r := New(g)
			core, logs := observer.New(zap.WarnLevel)
			r.SetLogger(zap.New(core))
			r.SetGoModules(map[string]string{"repo": "example.test/m"})

			require.Empty(t, r.ResolveGoModuleIncomingForFiles([]string{provider.FilePath}, nil))
			require.Zero(t, counter.rows, "the probe must not fall back to an unbounded read")
			warnings := logs.FilterMessage("resolver: incoming stub admission refused").All()
			require.Len(t, warnings, 1)
			fields := warnings[0].ContextMap()
			require.Equal(t, "go_module_incoming", fields["leg"])
			require.Equal(t, "graph does not support bounded incoming edges with metadata", fields["error"])
			outgoing := g.GetOutEdges(caller.ID)
			require.Len(t, outgoing, 1)
			require.Equal(t, parkedGoPackage, outgoing[0].To)
			require.Equal(t, member, outgoing[0].Meta["go_extern_target"])
		})
	}
}

func TestGoModuleSaveIncomingReadBound(t *testing.T) {
	const limit = graph.MaxIncomingSourceCandidateRows
	const member = "dep::example.test/m/p::F"
	const missing = "dep::example.test/m/p::Missing"
	const wantCaller = "repo/q/use.go::Want"
	const rawCaller = "repo/q/use.go::Raw"
	for _, backend := range []string{"memory", "sqlite"} {
		for _, tc := range []struct {
			name        string
			missingRows int
			refused     bool
		}{
			{"complete_at_cap", limit - 2, false},
			{"refused_over_cap", limit, true},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				var base graph.Store = graph.New()
				if backend == "sqlite" {
					db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, db.Close()) })
					base = db
				}
				provider := &graph.Node{ID: "repo/p/a.go::F", Name: "F", FilePath: "repo/p/a.go", Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"}
				nodes := []*graph.Node{provider}
				var edges []*graph.Edge
				addCall := func(id, target, marker string) {
					const file = "repo/q/use.go"
					nodes = append(nodes, &graph.Node{ID: id, Name: id[len(file)+2:], FilePath: file, Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"})
					edge := &graph.Edge{From: id, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 1}
					if marker != "" {
						edge.Meta = map[string]any{"go_extern_target": marker}
					}
					edges = append(edges, edge)
				}
				addCall(wantCaller, parkedGoPackage, member)
				// A raw exact stub shares the cap and must not bind from a partial read either.
				addCall(rawCaller, member, "")
				for i := range tc.missingRows {
					addCall(fmt.Sprintf("repo/q/use.go::Other%d", i), parkedGoPackage, missing)
				}
				base.AddBatch(nodes, edges)
				g := &goModuleSaveReadCounter{Store: base}
				r := New(g)
				core, logs := observer.New(zap.WarnLevel)
				r.SetLogger(zap.New(core))
				r.SetGoModules(map[string]string{"repo": "example.test/m"})

				files := r.ResolveGoModuleIncomingForFiles([]string{provider.FilePath}, nil)
				warnings := logs.FilterMessage("resolver: incoming stub admission refused").All()
				if tc.refused {
					require.Equal(t, limit+1, g.rows, "the probe may read only the cap and one proof row")
					require.Len(t, warnings, 1)
					fields := warnings[0].ContextMap()
					require.Equal(t, "go_module_incoming", fields["leg"])
					require.EqualValues(t, limit, fields["limit"])
					require.EqualValues(t, limit+1, fields["inspected"])
					require.Empty(t, files)
					require.Len(t, base.GetInEdges(parkedGoPackage), tc.missingRows+1)
					require.Equal(t, parkedGoPackage, base.GetOutEdges(wantCaller)[0].To)
					require.Equal(t, member, base.GetOutEdges(rawCaller)[0].To)
					require.Empty(t, base.GetInEdges(provider.ID))
					return
				}
				require.Equal(t, limit, g.rows)
				require.Empty(t, warnings)
				require.Equal(t, []string{"repo/q/use.go"}, files)
				require.Equal(t, provider.ID, base.GetOutEdges(wantCaller)[0].To)
				require.Equal(t, provider.ID, base.GetOutEdges(rawCaller)[0].To)
				parked := base.GetInEdges(parkedGoPackage)
				require.Len(t, parked, tc.missingRows)
				for _, edge := range parked {
					require.Equal(t, missing, edge.Meta["go_extern_target"])
				}
			})
		}
	}
}

// A store can drop a resolved batch. The owning resolver must not then
// request test projection work for a call that is still parked.
func TestGoModuleSaveDroppedBatchDoesNotNotifyTestProjection(t *testing.T) {
	base := graph.New()
	g := &goModuleSaveRejectingWriter{Graph: base}
	provider := &graph.Node{ID: "repo/p/a.go::F", Name: "F", FilePath: "repo/p/a.go", Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"}
	caller := &graph.Node{ID: "repo/q/use_test.go::TestUse", Name: "TestUse", FilePath: "repo/q/use_test.go", Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"}
	base.AddBatch([]*graph.Node{provider, caller}, []*graph.Edge{{
		From: caller.ID, To: parkedGoPackage, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 1,
		Meta: map[string]any{"go_extern_target": "dep::example.test/m/p::F"},
	}})
	r := New(g)
	r.SetGoModules(map[string]string{"repo": "example.test/m"})

	require.Empty(t, r.ResolveGoModuleIncomingForFiles([]string{provider.FilePath}, nil))
	require.Len(t, g.rejected, 1, "fixture must reject an actual retarget attempt")
	require.Equal(t, provider.ID, g.rejected[0].Edge.To)
	require.Empty(t, r.TakeRetargetedTestCallFiles())
	outgoing := base.GetOutEdges(caller.ID)
	require.Len(t, outgoing, 1)
	require.Equal(t, parkedGoPackage, outgoing[0].To)
}

type goModuleSaveRejectingWriter struct {
	*graph.Graph
	rejected []graph.EdgeReindex
}

func (g *goModuleSaveRejectingWriter) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	g.rejected = append(g.rejected, batch...)
	return false
}
