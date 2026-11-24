package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildProjectionClosureProbe(t *testing.T) {
	const (
		caller = "app/uses/main.ts"
		steady = "app/steady/main.ts"
		barrel = "lib/barrel/index.vue"
		leaf   = "lib/leaf/value.ts"
		other  = "lib/other/value.ts"
		local  = "lib/steady/value.ts"
	)
	g := graph.New()
	for file, lang := range map[string]string{
		caller: "typescript", steady: "typescript", barrel: "vue",
		leaf: "typescript", other: "typescript", local: "typescript",
	} {
		g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: file,
			FilePath: file, Language: lang, RepoPrefix: graph.RepoPrefixOfID(file)})
	}
	add := func(from, to string, kind graph.EdgeKind, recordingPath string, line int) graph.EdgeIdentity {
		edge := &graph.Edge{From: from, To: to, Kind: kind, FilePath: recordingPath, Line: line}
		g.AddEdge(edge)
		return graph.EdgeIdentityFor(edge)
	}
	// Plant settled input rows, not a second resolver run. Attribution is
	// supplied independently by full key, not by the recording path suffix.
	importBarrel := add(caller, barrel, graph.EdgeImports, caller, 1)
	importSteady := add(steady, local, graph.EdgeImports, steady, 1)
	deferred := add(barrel, leaf, graph.EdgeReExports, "recorded.ts", 2)
	unknown := add(barrel, other, graph.EdgeReExports, "recorded.ts", 3)
	outOfScope := add(barrel, local, graph.EdgeImports, barrel, 4)
	pending := add(caller, "unresolved::missing", graph.EdgeImports, caller, 5)
	keys := []graph.EdgeIdentity{importBarrel, importSteady, deferred, unknown, outOfScope, pending}
	require.Len(t, g.FindEdgesByIdentities(keys), len(keys))

	r := New(g)
	repos := map[string]struct{}{"app": {}}
	wantNative := map[string]map[string]struct{}{
		caller: {"app/uses": {}, "lib/barrel": {}, "lib/leaf": {}, "lib/other": {}},
		steady: {"app/steady": {}, "lib/steady": {}},
	}
	require.Equal(t, wantNative, r.buildImportClosureFiltered(repos))

	type dirs struct{ native, without []string }
	seenHops := make(map[graph.EdgeIdentity]int)
	seenCallers := make(map[string]dirs)
	r.RebuildProjectionEvidenceClosure = &RebuildProjectionClosureProbe{
		Hop: func(edge *graph.Edge, from, to graph.NodePlacement) (deferredHop, proved bool) {
			key := graph.EdgeIdentityFor(edge)
			seenHops[key]++
			require.Equal(t, key.From, from.FilePath)
			require.Equal(t, key.To, to.FilePath)
			return key == deferred || key == unknown, key != unknown
		},
		Caller: func(file string, native, without []string) {
			require.NotContains(t, seenCallers, file)
			seenCallers[file] = dirs{native, without}
		},
	}
	require.Equal(t, wantNative, r.buildImportClosureFiltered(repos))
	require.Equal(t, map[graph.EdgeIdentity]int{
		importBarrel: 1, importSteady: 1, deferred: 1, unknown: 1,
	}, seenHops)
	require.Equal(t, map[string]dirs{
		caller: {
			native:  []string{"app/uses", "lib/barrel", "lib/leaf", "lib/other"},
			without: []string{"app/uses", "lib/barrel", "lib/other"},
		},
		steady: {
			native:  []string{"app/steady", "lib/steady"},
			without: []string{"app/steady", "lib/steady"},
		},
	}, seenCallers)
	require.Len(t, g.FindEdgesByIdentities(keys), len(keys))
	require.Equal(t, len(keys), g.EdgeCount())
}
