package store_pebble

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildRelationClosureBridgeOneHop(t *testing.T) {
	ctx := t.Context()
	b, err := OpenBuild(filepath.Join(t.TempDir(), "worker"), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	keep := func(string) (bool, error) { return true, nil }
	add := func(file, lang, name string, sites ...string) {
		t.Helper()
		nodes := []*graph.Node{{ID: file, FilePath: file, Kind: graph.KindFile, Language: lang},
			{ID: file + "::" + name, FilePath: file, Name: name, Kind: graph.KindFunction, Language: lang}}
		facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}, EffectiveLanguage: lang, Nodes: nodes}
		for i, site := range sites {
			facts.Edges = append(facts.Edges, &graph.Edge{From: nodes[1].ID, To: "unresolved::" + site, Kind: graph.EdgeCalls, FilePath: file, Line: i + 1})
		}
		if RebuildLinkedExtractor(lang) {
			require.NoError(t, b.AddParsedFileSelected("", facts, keep, true))
		} else {
			require.NoError(t, b.AddRebuildDeferredFile("", facts, keep))
		}
	}
	add("caller.ts", "typescript", "Caller", "first", "second", "untouched")
	add("initial.ts", "typescript", "A")
	add("alternate.ts", "typescript", "B")
	add("two-hop.ts", "typescript", "C")
	add("unrelated.ts", "typescript", "D")
	add("held.py", "python", "A", "held")
	calls := make(map[string]int)
	rules := RebuildRelationClosureRules{
		Node: func(n *graph.Node, _ bool, emit RebuildRelationClosureEmit) error {
			if n.Kind != graph.KindFunction {
				return nil
			}
			kind := RebuildRelationName
			if n.Name == "B" {
				kind = RebuildRelationPath
			}
			return emit(kind, n.Name)
		},
		Edge: func(*graph.Edge, *graph.Node, *graph.Node, bool, RebuildRelationClosureEmit, RebuildRelationClosureSeed) error {
			return nil
		},
		Bridge: func(e *graph.Edge, _, _ *graph.Node, bridge RebuildRelationClosureBridge) error {
			site := graph.UnresolvedName(e.To)
			calls[site]++
			switch site {
			case "first":
				if err := bridge(RebuildRelationName, "A", RebuildRelationPath, "B"); err != nil {
					return err
				}
				return bridge(RebuildRelationName, "A", RebuildRelationPath, "B")
			case "second":
				return bridge(RebuildRelationPath, "B", RebuildRelationName, "C")
			case "untouched":
				return bridge(RebuildRelationName, "missing", RebuildRelationName, "D")
			case "held":
				return bridge(RebuildRelationName, "A", RebuildRelationName, "D")
			}
			return nil
		},
	}
	stats, err := b.MarkRebuildRelationClosures(ctx, []string{"python"}, rules)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"first": 1, "second": 1, "untouched": 1}, calls)
	require.EqualValues(t, 1, stats.Name)
	require.EqualValues(t, 1, stats.Path)
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage([]string{"python"}))
	_, err = b.prepareIsolationScopes(ctx)
	require.NoError(t, err)
	var got []RebuildIsolationAffectedScope
	require.NoError(t, pendingVisit(ctx, b.pending, []byte{familyIsolation}, func(r row) error {
		scope, err := decodeIsolationScope(r.key, r.value)
		if err == nil {
			got = append(got, scope)
		}
		return err
	}))
	require.Equal(t, []RebuildIsolationAffectedScope{
		{FilePath: "alternate.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "initial.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
	}, got)
}

func TestRebuildRelationClosureNodeBridgeOneHop(t *testing.T) {
	ctx := t.Context()
	b, err := OpenBuild(filepath.Join(t.TempDir(), "worker"), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	keep := func(string) (bool, error) { return true, nil }
	add := func(file, lang, name string) {
		t.Helper()
		nodes := []*graph.Node{{ID: file, FilePath: file, Kind: graph.KindFile, Language: lang},
			{ID: file + "::" + name, FilePath: file, Name: name, Kind: graph.KindFunction, Language: lang}}
		facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}, EffectiveLanguage: lang, Nodes: nodes}
		if RebuildLinkedExtractor(lang) {
			require.NoError(t, b.AddParsedFileSelected("", facts, keep, true))
		} else {
			require.NoError(t, b.AddRebuildDeferredFile("", facts, keep))
		}
	}
	add("alternate.ts", "typescript", "B")
	add("next.ts", "typescript", "C")
	add("unrelated.ts", "typescript", "D")
	add("registrar.ts", "typescript", "register")
	add("held.py", "python", "A")
	calls := make(map[string]int)
	rules := RebuildRelationClosureRules{
		Node: func(n *graph.Node, _ bool, emit RebuildRelationClosureEmit) error {
			if n.Kind == graph.KindFunction {
				return emit(RebuildRelationName, n.Name)
			}
			return nil
		},
		Edge: func(*graph.Edge, *graph.Node, *graph.Node, bool, RebuildRelationClosureEmit, RebuildRelationClosureSeed) error {
			return nil
		},
		NodeBridge: func(n *graph.Node, bridge RebuildRelationClosureBridge) error {
			calls[n.ID]++
			switch n.Name {
			case "register":
				return bridge(RebuildRelationName, "A", RebuildRelationName, "B")
			case "B":
				return bridge(RebuildRelationName, "B", RebuildRelationName, "C")
			case "A":
				return bridge(RebuildRelationName, "A", RebuildRelationName, "D")
			}
			return nil
		},
	}
	stats, err := b.MarkRebuildRelationClosures(ctx, []string{"python"}, rules)
	require.NoError(t, err)
	require.Equal(t, map[string]int{
		"alternate.ts": 1, "alternate.ts::B": 1, "next.ts": 1, "next.ts::C": 1,
		"unrelated.ts": 1, "unrelated.ts::D": 1, "registrar.ts": 1, "registrar.ts::register": 1,
	}, calls)
	require.EqualValues(t, 1, stats.Name)
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage([]string{"python"}))
	_, err = b.prepareIsolationScopes(ctx)
	require.NoError(t, err)
	var got []RebuildIsolationAffectedScope
	require.NoError(t, pendingVisit(ctx, b.pending, []byte{familyIsolation}, func(r row) error {
		scope, err := decodeIsolationScope(r.key, r.value)
		if err == nil {
			got = append(got, scope)
		}
		return err
	}))
	require.Equal(t, []RebuildIsolationAffectedScope{
		{FilePath: "alternate.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
	}, got)
}
