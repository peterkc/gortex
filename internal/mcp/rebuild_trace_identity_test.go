package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/callpath"
	"github.com/zzet/gortex/internal/graph"
)

func TestSelectedTraceProjection(t *testing.T) {
	const caller, target = "a/probe.ts::Caller", "a/probe.ts::Target"
	leaf := func(id, path, owner string) *graph.Node {
		return &graph.Node{ID: id, FilePath: path, RepoPrefix: owner, Kind: graph.KindFunction, StartLine: 1, Language: "typescript"}
	}
	for _, tt := range []struct {
		name                     string
		nativeTarget, fullTarget *graph.Node
		missing                  bool
	}{
		{"equal", leaf(target, "a/probe.ts", "a"), leaf("probe.ts::Target", "probe.ts", ""), false},
		{"native_only", leaf(target, "a/probe.ts", "a"), nil, true},
		{"full_only", nil, leaf("probe.ts::Target", "probe.ts", ""), true},
		{"projected_id_disagrees", leaf(target, "a/probe.ts", "a"), leaf("probe.ts::Target", "probe.ts", "other"), true},
		{"projected_path_disagrees", leaf(target, "a/old.ts", "a"), leaf("probe.ts::Target", "probe.ts", ""), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			full := graph.New()
			full.AddNode(leaf("probe.ts::Caller", "probe.ts", ""))
			if tt.fullTarget != nil {
				full.AddNode(tt.fullTarget)
				full.AddEdge(&graph.Edge{From: "probe.ts::Caller", To: tt.fullTarget.ID, Kind: graph.EdgeCalls})
			}
			nativeNode := func(id string) *graph.Node {
				if id == target {
					return tt.nativeTarget
				}
				return leaf(caller, "a/probe.ts", "a")
			}
			read := &rebuildRead{checkout: RebuildSnapshotPin{searchPrefix: "a", searchWorkspace: "a", searchProject: "a"}}
			result := callpath.New(newRebuildTraceReader(full, read, nativeNode, caller, target)).ShortestPath(caller, target, callpath.Options{})
			if tt.missing {
				require.False(t, result.Found)
				require.NotNil(t, result.Gap)
				require.Equal(t, callpath.ReasonSinkNotFound, result.Gap.Reason)
				require.Empty(t, result.Paths)
				return
			}
			require.True(t, result.Found)
			require.Len(t, result.Paths, 1)
			require.Equal(t, []string{caller, target}, result.Paths[0].Nodes)
		})
	}
}
