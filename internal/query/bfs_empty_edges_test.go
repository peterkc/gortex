package query

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestNativeBFSEmptyEdgeShape(t *testing.T) {
	const id = "repo/a.ts::seed"
	g := graph.New()
	g.AddNode(&graph.Node{ID: id, Name: "seed", Kind: graph.KindFunction, RepoPrefix: "repo", WorkspaceID: "space", ProjectID: "project"})
	noBFS := struct{ graph.Reader }{g}
	selected := &admissionGateSpy{Graph: g, reads: map[string]int{}}
	for _, tc := range []struct {
		name   string
		reader graph.Reader
		opts   QueryOptions
		// nil kinds means a bidirectional walk, not a caller walk.
		noKinds bool
		want    string
	}{
		{name: "hop_set", reader: g, want: "[]"},
		{name: "no_capability", reader: noBFS, want: "null"},
		{name: "selected_admission", reader: selected, want: "null"},
		{name: "no_kinds", reader: g, noKinds: true, want: "null"},
		{name: "workspace", reader: g, opts: QueryOptions{WorkspaceID: "space"}, want: "null"},
		{name: "repo_allow", reader: g, opts: QueryOptions{RepoAllow: map[string]bool{"repo": true}}, want: "null"},
		{name: "exclude_tests", reader: g, opts: QueryOptions{ExcludeTests: true}, want: "null"},
		{name: "include_dispatch", reader: g, opts: QueryOptions{IncludeDispatch: true}, want: "null"},
		{name: "project_alone_keeps_hop_set", reader: g, opts: QueryOptions{ProjectID: "project"}, want: "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEngine(g).WithReader(tc.reader)
			var sg *SubGraph
			if tc.noKinds {
				sg = e.bfs(id, tc.opts, false, nil)
			} else {
				sg = e.GetCallers(id, tc.opts)
				require.Equal(t, tc.want == "[]", e.CallerUsesHopSet(tc.opts))
			}
			require.Len(t, sg.Nodes, 1)
			require.Empty(t, sg.Edges)
			body, err := json.Marshal(sg.Edges)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(body))
		})
	}
}
