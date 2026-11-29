package store_pebble_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

func TestRebuildBridgeIsolationSiteCoverage(t *testing.T) {
	const (
		first  = "first.ts"
		later  = "later.ts"
		caller = "caller.ts"
		impl   = "method.ts"
	)
	for _, tc := range []struct {
		name, pass, nativeSite, cause string
		localCaller, reverse, collide bool
		laterCollide, unmatched       bool
		scopes                        []string
	}{
		{name: "RN caller at recording file", pass: resolver.SynthReactNative, localCaller: true, nativeSite: first, cause: "held-endpoint", scopes: []string{first}},
		{name: "Expo caller at recording file", pass: resolver.SynthExpoModules, localCaller: true, nativeSite: first, cause: "held-endpoint", scopes: []string{first}},
		{name: "first duplicate is marker", pass: resolver.SynthReactNative, nativeSite: first, cause: "held-endpoint", scopes: []string{caller, first}},
		{name: "first duplicate is not marker", pass: resolver.SynthReactNative, reverse: true, nativeSite: later, cause: "held-endpoint", scopes: []string{caller, later}},
		{name: "earlier marker lost to collision", pass: resolver.SynthReactNative, collide: true, nativeSite: later, cause: "rn-bridge", scopes: []string{caller, first, later}},
		{name: "lost marker and held Expo gate", pass: resolver.SynthExpoModules, collide: true, nativeSite: later, cause: "expo-bridge", scopes: []string{caller, first, later, impl}},
		{name: "later marker lost after proved first site", pass: resolver.SynthReactNative, laterCollide: true, nativeSite: first, cause: "held-endpoint", scopes: []string{caller, first}},
		{name: "lost marker without method candidates", pass: resolver.SynthReactNative, laterCollide: true, unmatched: true, nativeSite: first, cause: "held-endpoint", scopes: []string{caller, first}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callerID := caller + "::run"
			if tc.localCaller {
				callerID = first + "::run"
			}
			marker := &graph.Edge{From: callerID, To: "unresolved::rn::Calendar::create", Kind: graph.EdgeCalls, FilePath: first, Line: 17,
				Meta: map[string]any{"via": "rn.native", "rn_module": "Calendar", "rn_method": "create"}}
			next := *marker
			next.FilePath, next.Line = later, 3
			nonMarker := *marker
			nonMarker.Meta = nil
			firstEdges := []*graph.Edge{marker}
			switch {
			case tc.collide:
				// The stationary non-marker wins the move at the first site.
				nonMarker.To = first + "::stationary"
				firstEdges = append(firstEdges, &nonMarker)
			case tc.reverse:
				firstEdges = []*graph.Edge{&nonMarker, marker}
			case !tc.localCaller:
				firstEdges = append(firstEdges, &nonMarker)
			}
			deferred := "java"
			if tc.pass == resolver.SynthExpoModules {
				deferred = "swift"
			}
			method := &graph.Node{ID: "Calendar::create", Name: "create", Kind: graph.KindMethod, FilePath: "native.txt", Language: deferred,
				Meta: map[string]any{"rn_module": "Calendar", "rn_method": "create", "expo_module": "Calendar", "expo_method": "create"}}
			var facts []store_pebble.ParseFacts
			add := func(file, language string, nodes []*graph.Node, edges ...*graph.Edge) {
				facts = append(facts, store_pebble.ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}, EffectiveLanguage: language, Nodes: nodes, Edges: edges})
			}
			if !tc.localCaller {
				add(caller, "typescript", []*graph.Node{{ID: callerID, Name: "run", Kind: graph.KindFunction, FilePath: caller, Language: "typescript"}})
			}
			firstNodes := []*graph.Node{{ID: first, Name: first, Kind: graph.KindFile, FilePath: first, Language: "typescript"}}
			if tc.localCaller {
				// Native marker emission requires an enclosing function node.
				firstNodes = append(firstNodes, &graph.Node{ID: callerID, Name: "run", Kind: graph.KindFunction, FilePath: first, Language: "typescript", StartLine: 1, EndLine: 20})
			}
			if tc.collide {
				firstNodes = append(firstNodes, &graph.Node{ID: nonMarker.To, Name: "stationary", Kind: graph.KindFunction, FilePath: first, Language: "typescript"})
			}
			add(first, "typescript", firstNodes, firstEdges...)
			if tc.unmatched {
				next.To = "unresolved::rn::Other::create"
				next.Meta = map[string]any{"via": "rn.native", "rn_module": "Other", "rn_method": "create"}
			}
			if tc.laterCollide {
				stationary := next
				stationary.To, stationary.Meta = later+"::stationary", nil
				add(later, "typescript", []*graph.Node{{ID: stationary.To, Name: "stationary", Kind: graph.KindFunction, FilePath: later, Language: "typescript"}}, &next, &stationary)
			} else {
				add(later, "typescript", nil, &next)
			}
			if tc.collide {
				last := next
				last.FilePath = "last.ts"
				add(last.FilePath, "typescript", nil, &last)
			}
			if tc.collide && tc.pass == resolver.SynthExpoModules {
				add("family.swift", deferred, []*graph.Node{{ID: "Family", Name: "Family", Kind: graph.KindType, FilePath: "family.swift", Language: deferred}})
				method.FilePath, method.Language = impl, "typescript"
			}
			add(method.FilePath, method.Language, []*graph.Node{method})
			native, err := store_sqlite.Open(filepath.Join(t.TempDir(), "native.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, native.Close()) })
			for _, f := range facts {
				require.NoError(t, native.AddBatchChecked(f.Nodes, f.Edges))
			}
			var moves []graph.EdgeReindex
			if tc.collide {
				moved := *marker
				moved.To = nonMarker.To
				moves = []graph.EdgeReindex{{Edge: &moved, OldTo: marker.To}}
				require.True(t, native.ReindexEdgesApplied(moves))
			} else if tc.laterCollide {
				moved := next
				moved.To = later + "::stationary"
				moves = []graph.EdgeReindex{{Edge: &moved, OldTo: next.To}}
				require.True(t, native.ReindexEdgesApplied(moves))
			}
			selection, err := resolver.NewFrameworkSynthesizerSelection([]string{tc.pass})
			require.NoError(t, err)
			report := resolver.RunFrameworkSynthesizersWithSelection(native, selection)
			require.NoError(t, report.Err)
			var sites []string
			for e := range native.EdgesByKind(graph.EdgeCalls) {
				if e.From == callerID && e.To == method.ID {
					sites = append(sites, e.FilePath)
					if e.FilePath == first {
						require.Equal(t, marker.Line, e.Line)
					} else {
						require.Equal(t, next.Line, e.Line)
					}
				}
			}
			require.Equal(t, []string{tc.nativeSite}, sites)
			checkBridgeSiteCoverage(t, facts, moves, selection, tc.pass, deferred, tc.cause, tc.scopes)
		})
	}
}

func checkBridgeSiteCoverage(t *testing.T, facts []store_pebble.ParseFacts, moves []graph.EdgeReindex,
	selection resolver.FrameworkSynthesizerSelection, pass, deferred, cause string, affected []string,
) {
	t.Helper()
	ctx := t.Context()
	b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	const incarnation = "0198abcd-0123-7abc-8def-0123456789ab"
	head, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, head.Close()) })
	var files []store_pebble.ManifestFile
	var selected []store_pebble.ParseFacts
	languages := make(map[string]string)
	keep := func(string) (bool, error) { return true, nil }
	for _, f := range facts {
		file, language := f.File.FilePath, f.EffectiveLanguage
		languages[file] = language
		files = append(files, store_pebble.ManifestFile{Path: file, Language: language, Kind: 'f'})
		if language == deferred {
			require.NoError(t, b.AddRebuildDeferredFile("", f, keep))
		} else {
			require.NoError(t, b.AddParsedFileSelected("", f, keep, true))
			selected = append(selected, f)
		}
	}
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), files, store_pebble.Witness{
		Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
	}, incarnation)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, manifest)
	require.NoError(t, err)
	fileGraph, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, incarnation)
	require.NoError(t, err)
	base, err := b.RetainFileGraph(ctx, fileGraph)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, fileGraph)
	require.NoError(t, err)
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	if len(moves) != 0 {
		require.NoError(t, b.ApplyLinkReindexes(ctx, moves))
	}
	frozen, err := resolver.FreezeRebuildFrameworkSelection(ctx, b.RebuildView(), selection)
	require.NoError(t, err)
	receipts := func(yield func(store_pebble.ParseFacts, error) bool) {
		for _, f := range selected {
			if !yield(f, nil) {
				return
			}
		}
	}
	require.NoError(t, resolver.MarkRebuildFrameworkIsolation(ctx, b, selection, frozen, pass, func(file string) string { return languages[file] }, receipts))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage([]string{deferred}))
	relations, err := b.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	snap := head.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	for _, f := range selected {
		if !slices.Contains(affected, f.File.FilePath) {
			require.NoError(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{f.File.FilePath}))
		}
	}
	var want []store_pebble.RebuildIsolationAffectedScope
	for _, file := range affected {
		scope := store_pebble.RebuildIsolationAffectedScope{FilePath: file, SupportedLanguage: "typescript", DeferredLanguage: deferred, Cause: cause, Count: 1}
		want = append(want, scope)
		var missing *store_pebble.ErrLinksNotAvailable
		require.ErrorAs(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{file}), &missing)
		require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{scope}, missing.Affected)
	}
	var missing *store_pebble.ErrLinksNotAvailable
	require.ErrorAs(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, nil), &missing)
	require.ElementsMatch(t, want, missing.Affected)
	require.NoError(t, snap.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{"unrelated.ts"}))
}
