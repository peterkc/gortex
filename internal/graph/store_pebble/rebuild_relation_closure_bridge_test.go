package store_pebble

import (
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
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

func TestRebuildRelationClosureBridgeRefusesInvalidKinds(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input, output RebuildRelationClosure
	}{
		{"invalid input", 0, RebuildRelationName},
		{"invalid output", RebuildRelationName, RebuildRelationGuardReexport + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			err := b.withWrites(func() error {
				return b.recordRebuildRelationBridge(tc.input, "from", tc.output, "to")
			})
			require.ErrorContains(t, err, "invalid relation closure bridge kind")
			assertRebuildClosureRefused(t, b, err)
		})
	}
}

func TestRebuildRelationClosureBridgeRefusesMalformedRows(t *testing.T) {
	from := rebuildClosureGroup(RebuildRelationName, "from")[3:]
	to := rebuildClosureGroup(RebuildRelationPath, "to")[3:]
	pair := append(rebuildHoldoutKey(rebuildClosureBridgeColumn, from), to...)
	seed := append(rebuildHoldoutKey(rebuildClosureColumn, from), 0)
	seed = seed[:len(seed):len(seed)]
	propagated := rebuildHoldoutKey(rebuildClosurePropagatedColumn, to)
	propagated = propagated[:len(propagated):len(propagated)]
	for _, tc := range []struct {
		name, want string
		key, value []byte
		bridge     bool
	}{
		{"short bridge", "invalid relation closure bridge row", pair[:len(pair)-1], nil, false},
		{"bridge value", "invalid relation closure bridge row", pair, []byte{1}, false},
		{"bridge kind", "invalid relation closure bridge kind", append(rebuildHoldoutKey(rebuildClosureBridgeColumn, append([]byte{0}, from[1:]...)), to...), nil, false},
		{"short seed", "invalid relation closure bridge seed", seed, nil, true},
		{"empty seed", "invalid relation closure bridge seed", keyStrings(seed, ""), nil, true},
		{"trailing seed", "invalid relation closure bridge seed", keyStrings(seed, "python", "extra"), nil, true},
		{"seed value", "invalid relation closure bridge seed", keyStrings(seed, "python"), []byte{1}, true},
		{"short propagated", "invalid propagated relation closure row", propagated, nil, false},
		{"propagated value", "invalid propagated relation closure row", keyStrings(propagated, "python"), []byte{1}, false},
		{"propagated kind", "invalid propagated relation closure row", keyStrings(rebuildHoldoutKey(rebuildClosurePropagatedColumn, append([]byte{0}, to[1:]...)), "python"), nil, false},
		{"empty propagated", "invalid propagated relation closure language", keyStrings(propagated, ""), nil, false},
		{"trailing propagated", "invalid propagated relation closure language", keyStrings(propagated, "python", "extra"), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			if tc.bridge {
				require.NoError(t, b.pending.Set(pair, nil, pebble.NoSync))
			}
			require.NoError(t, b.pending.Set(tc.key, tc.value, pebble.NoSync))
			err := b.withWrites(func() error {
				return b.propagateRebuildRelationBridges(t.Context())
			})
			require.ErrorContains(t, err, tc.want)
			assertRebuildClosureRefused(t, b, err)
		})
	}
}

func TestRebuildRelationClosureGuardNoSeenFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		seen bool
		want []RebuildIsolationAffectedScope
	}{
		{
			name: "unseen deferred language",
			want: []RebuildIsolationAffectedScope{
				{FilePath: "eligible.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
			},
		},
		{name: "seen without activation", seen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			ctx := t.Context()
			keep := func(string) (bool, error) { return true, nil }
			for _, n := range []*graph.Node{
				{ID: "eligible.ts::Eligible", FilePath: "eligible.ts", Name: "Eligible", Kind: graph.KindFunction, Language: "typescript"},
				{ID: "unmarked.ts::Unmarked", FilePath: "unmarked.ts", Name: "Unmarked", Kind: graph.KindFunction, Language: "typescript"},
			} {
				facts := ParseFacts{File: graph.FileMetaRow{FilePath: n.FilePath, NodeCount: 1}, EffectiveLanguage: n.Language, Nodes: []*graph.Node{n}}
				if n.Name == "Eligible" {
					facts.Edges = []*graph.Edge{{From: n.ID, To: "unresolved::Eligible", Kind: graph.EdgeCalls, FilePath: n.FilePath, Line: 1}}
				}
				require.NoError(t, b.AddParsedFileSelected("", facts, keep, true))
			}
			// The deferred census includes python even when no held input wins.
			held := ParseFacts{File: graph.FileMetaRow{FilePath: "held.py"}, EffectiveLanguage: "python"}
			if tc.seen {
				held.Nodes = []*graph.Node{{ID: "held.py", FilePath: "held.py", Kind: graph.KindFile, Language: "python"}}
				held.File.NodeCount = len(held.Nodes)
			}
			require.NoError(t, b.AddRebuildDeferredFile("", held, keep))
			var sites int
			rules := RebuildRelationClosureRules{
				Node: func(n *graph.Node, held bool, emit RebuildRelationClosureEmit) error {
					if !held && n.Kind == graph.KindFunction {
						return emit(RebuildRelationGuardReexport, n.Name)
					}
					return nil
				},
				Edge: func(*graph.Edge, *graph.Node, *graph.Node, bool, RebuildRelationClosureEmit, RebuildRelationClosureSeed) error {
					return nil
				},
				GuardEligible: func(e *graph.Edge, _ *graph.Node, mark func(string) error) error {
					sites++
					return mark(graph.UnresolvedName(e.To))
				},
			}
			deferred := []string{"python"}
			stats, err := b.MarkRebuildRelationClosures(ctx, deferred, rules)
			require.NoError(t, err)
			require.Equal(t, 1, sites)
			require.EqualValues(t, len(tc.want), stats.GuardReexport)
			require.NoError(t, b.IsolateRebuildLinks(ctx))
			require.NoError(t, b.FinishRebuildRelationClosures(ctx))
			require.NoError(t, b.RestoreRebuildDeclarations(ctx))
			require.NoError(t, b.CheckRebuildIsolationCoverage(deferred))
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
			require.Equal(t, tc.want, got)
		})
	}
}

func TestRebuildRelationClosureGuardRefusesMalformedEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, token, want string
		key, value        []byte
	}{
		{name: "empty token", want: "invalid relation guard eligibility token"},
		{name: "activation is not a site", token: RebuildRelationGuardScope, want: "invalid relation guard eligibility token"},
		{name: "eligibility with language", key: keyStrings(append(rebuildClosureGroup(RebuildRelationGuardReexport, "candidate"), 0), "vue"), want: "invalid relation guard eligibility marker"},
		{name: "eligibility with value", key: append(rebuildClosureGroup(RebuildRelationGuardReexport, "candidate"), 0), value: []byte{1}, want: "invalid relation guard eligibility marker"},
		{name: "activation without language", key: append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0), want: "invalid relation guard activation seed"},
		{name: "activation trailing language", key: keyStrings(append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0), "vue", "extra"), want: "invalid relation guard activation seed"},
		{name: "activation empty language", key: keyStrings(append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0), ""), want: "invalid relation guard activation seed"},
		{name: "activation with value", key: keyStrings(append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0), "vue"), value: []byte{1}, want: "invalid relation guard activation seed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			err := b.withWrites(func() error {
				if tc.key == nil {
					return b.recordRebuildGuardEligibility(tc.token)
				}
				if err := b.pending.Set(tc.key, tc.value, pebble.NoSync); err != nil {
					return err
				}
				count, err := b.applyRebuildRelationClosure(t.Context(), RebuildRelationGuardReexport)
				require.Zero(t, count)
				return err
			})
			require.ErrorContains(t, err, tc.want)
			require.ErrorIs(t, err, errInvalidRecord)
			assertRebuildClosureRefused(t, b, err)
		})
	}
}
