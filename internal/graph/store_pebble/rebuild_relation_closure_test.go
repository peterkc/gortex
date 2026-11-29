package store_pebble

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildRelationClosuresJoinAndDedupe(t *testing.T) {
	ctx := t.Context()
	b, err := OpenBuild(filepath.Join(t.TempDir(), "worker"), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	keep := func(string) (bool, error) { return true, nil }
	add := func(file, language, name string) {
		t.Helper()
		nodes := []*graph.Node{{ID: file, FilePath: file, Name: file, Kind: graph.KindFile, Language: language},
			{ID: file + "::" + name, FilePath: file, Name: name, Kind: graph.KindFunction, Language: language}}
		facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}, EffectiveLanguage: language, Nodes: nodes}
		if RebuildLinkedExtractor(language) {
			require.NoError(t, b.AddParsedFileSelected("", facts, keep, true))
		} else {
			require.NoError(t, b.AddRebuildDeferredFile("", facts, keep))
		}
	}
	add("a.ts", "typescript", "Both")
	add("b.ts", "typescript", "Both")
	add("unrelated.ts", "typescript", "Other")
	add("a.py", "python", "Both")
	add("b.java", "java", "Both")
	rules := RebuildRelationClosureRules{
		Node: func(n *graph.Node, _ bool, emit RebuildRelationClosureEmit) error {
			if n.Kind != graph.KindFunction {
				return nil
			}
			for _, kind := range []RebuildRelationClosure{RebuildRelationName, RebuildRelationPath, RebuildRelationPass} {
				if err := emit(kind, n.Name); err != nil {
					return err
				}
				if err := emit(kind, n.Name); err != nil {
					return err
				}
			}
			return nil
		},
		Edge: func(*graph.Edge, *graph.Node, *graph.Node, bool, RebuildRelationClosureEmit, RebuildRelationClosureSeed) error {
			t.Fatal("no edge input")
			return nil
		},
	}
	stats, err := b.MarkRebuildRelationClosures(ctx, []string{"java", "python"}, rules)
	require.NoError(t, err)
	require.EqualValues(t, 4, stats.Name)
	require.EqualValues(t, 4, stats.Path)
	require.EqualValues(t, 4, stats.Pass)
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	// Only this exact pair is already partial. The other language at a.ts
	// and both pairs at b.ts must still receive one coarse event.
	exact := RebuildIsolationAffectedScope{FilePath: "a.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-endpoint"}
	require.NoError(t, b.MarkRebuildIsolationAffected(ctx, exact, "raw"))
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage([]string{"java", "python"}))
	coverage, err := b.prepareIsolationScopes(ctx)
	require.NoError(t, err)
	require.Equal(t, []RebuildIsolationDependency{{"typescript", "java"}, {"typescript", "python"}}, coverage.IsolationDependencies)
	var scopes []RebuildIsolationAffectedScope
	require.NoError(t, pendingVisit(ctx, b.pending, []byte{familyIsolation}, func(r row) error {
		scope, err := decodeIsolationScope(r.key, r.value)
		if err == nil {
			scopes = append(scopes, scope)
		}
		return err
	}))
	exact.Count = 1
	require.Equal(t, []RebuildIsolationAffectedScope{
		{FilePath: "a.ts", SupportedLanguage: "typescript", DeferredLanguage: "java", Cause: "held-scope", Count: 1},
		exact,
		{FilePath: "b.ts", SupportedLanguage: "typescript", DeferredLanguage: "java", Cause: "held-scope", Count: 1},
		{FilePath: "b.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
	}, scopes)
}

func TestRebuildRelationClosuresSupportedOnly(t *testing.T) {
	b, err := OpenBuild(filepath.Join(t.TempDir(), "worker"), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	stats, err := b.MarkRebuildRelationClosures(t.Context(), nil, RebuildRelationClosureRules{})
	require.NoError(t, err)
	require.Zero(t, stats)
	require.NoError(t, b.FinishRebuildRelationClosures(t.Context()))
}
