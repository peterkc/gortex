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

func TestRebuildRelationClosureSiteExpansion(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind RebuildRelationClosure
	}{
		{"held import", RebuildRelationPath},
		{"held guard", RebuildRelationGuardReexport},
		{"unrelated held input", 0},
		{"no held files", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			ctx := t.Context()
			keep := func(string) (bool, error) { return true, nil }
			add := func(file, lang, name string, sites ...string) {
				t.Helper()
				n := &graph.Node{ID: file + "::" + name, FilePath: file, Name: name, Kind: graph.KindFunction, Language: lang}
				facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, EffectiveLanguage: lang, Nodes: []*graph.Node{n}}
				for i, site := range sites {
					facts.Edges = append(facts.Edges, &graph.Edge{From: n.ID, To: "unresolved::" + site, Kind: graph.EdgeCalls, FilePath: file, Line: i + 1})
				}
				if RebuildLinkedExtractor(lang) {
					require.NoError(t, b.AddParsedFileSelected("", facts, keep, true))
				} else {
					require.NoError(t, b.AddRebuildDeferredFile("", facts, keep))
				}
			}
			add("caller.ts", "typescript", "Caller", "import", "site", "site")
			add("elsewhere.ts", "typescript", "Elsewhere", "other", "later")
			add("terminal.go", "go", "Terminal")
			add("callback.ts", "typescript", "Callback")
			add("two-hop.ts", "typescript", "TwoHop")
			add("unrelated.ts", "typescript", "Unrelated")
			var deferred []string
			if tc.name != "no held files" {
				add("held.py", "python", "Held", "held")
				deferred = []string{"python"}
			}
			fileToken := RebuildRelationFileToken("factory", "caller.ts")
			otherToken := RebuildRelationFileToken("factory", "elsewhere.ts")
			calls := make(map[string]int)
			rules := RebuildRelationClosureRules{
				Node: func(n *graph.Node, held bool, emit RebuildRelationClosureEmit) error {
					if n.Kind != graph.KindFunction {
						return nil
					}
					if held {
						switch tc.kind {
						case RebuildRelationPath:
							if err := emit(tc.kind, "A"); err != nil {
								return err
							}
							return emit(tc.kind, "B")
						case RebuildRelationGuardReexport:
							return emit(tc.kind, RebuildRelationGuardScope)
						default:
							return emit(RebuildRelationPath, "C")
						}
					}
					if n.Name == "Callback" {
						return emit(RebuildRelationName, n.Name)
					}
					return emit(RebuildRelationPass, n.Name)
				},
				Edge: func(e *graph.Edge, _, _ *graph.Node, held bool, emit RebuildRelationClosureEmit, _ RebuildRelationClosureSeed) error {
					if !held && graph.UnresolvedName(e.To) == "site" {
						return emit(RebuildRelationPass, fileToken)
					}
					return nil
				},
				Bridge: func(e *graph.Edge, _, _ *graph.Node, bridge RebuildRelationClosureBridge) error {
					switch graph.UnresolvedName(e.To) {
					case "import":
						for _, token := range []string{"A", "B"} {
							if err := bridge(RebuildRelationPath, token, RebuildRelationPass, fileToken); err != nil {
								return err
							}
						}
						return bridge(RebuildRelationGuardReexport, RebuildRelationGuardScope, RebuildRelationPass, fileToken)
					case "later":
						return bridge(RebuildRelationPass, "Terminal", RebuildRelationPass, "TwoHop")
					}
					return nil
				},
				SiteExpand: func(e *graph.Edge, _, _ *graph.Node, expand RebuildRelationClosureExpand) error {
					site := graph.UnresolvedName(e.To)
					calls[site]++
					switch site {
					case "site":
						if err := expand(fileToken, RebuildRelationPass, "Terminal"); err != nil {
							return err
						}
						return expand(fileToken, RebuildRelationName, "Callback")
					case "other":
						return expand(otherToken, RebuildRelationPass, "Unrelated")
					case "held":
						return expand(fileToken, RebuildRelationPass, "Unrelated")
					}
					return nil
				},
			}
			stats, err := b.MarkRebuildRelationClosures(ctx, deferred, rules)
			require.NoError(t, err)
			if len(deferred) == 0 {
				require.Empty(t, calls)
				require.Zero(t, stats)
				return
			}
			require.Equal(t, map[string]int{"import": 1, "site": 2, "other": 1, "later": 1}, calls)
			var want []RebuildIsolationAffectedScope
			if tc.kind != 0 {
				require.EqualValues(t, 2, stats.Pass)
				require.EqualValues(t, 1, stats.Name)
				want = []RebuildIsolationAffectedScope{
					{FilePath: "callback.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
					{FilePath: "caller.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
					{FilePath: "terminal.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
				}
			} else {
				require.Zero(t, stats.Pass)
				require.Zero(t, stats.Name)
			}
			occupied, err := rebuildGuardHasPrefix(ctx, b.pending, rebuildHoldoutKey(rebuildClosureExpansionColumn, nil))
			require.NoError(t, err)
			require.False(t, occupied)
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
			require.Equal(t, want, got)
		})
	}
}

func TestRebuildRelationClosureSiteExpansionRefusesInvalidTokens(t *testing.T) {
	const fileToken = "pass-file:factory\x00caller.ts"
	for _, tc := range []struct {
		name, input, output, want string
		kind                      RebuildRelationClosure
	}{
		{"not file token", "ordinary", "Terminal", "invalid relation closure file token", RebuildRelationPass},
		{"missing file", "pass-file:factory\x00", "Terminal", "invalid relation closure file token", RebuildRelationPass},
		{"missing pass", "pass-file:\x00caller.ts", "Terminal", "invalid relation closure file token", RebuildRelationPass},
		{"invalid kind", fileToken, "Terminal", "invalid relation closure expansion output", 0},
		{"guard marker", fileToken, "Guard", "invalid relation closure expansion output", RebuildRelationGuardReexport},
		{"file to file", fileToken, "pass-file:observer\x00elsewhere.ts", "invalid relation closure expansion output", RebuildRelationPass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			err := b.withWrites(func() error {
				return b.recordRebuildRelationExpansion(tc.input, tc.kind, tc.output)
			})
			require.ErrorContains(t, err, tc.want)
			assertRebuildClosureRefused(t, b, err)
		})
	}
}

func TestRebuildRelationClosureSiteExpansionEmptyTokens(t *testing.T) {
	b := newBuild(t, FullProfile)
	fileToken := RebuildRelationFileToken("factory", "caller.ts")
	require.Equal(t, "pass-file:factory\x00caller.ts", fileToken)
	require.Empty(t, RebuildRelationFileToken("factory", ""))
	require.NoError(t, b.withWrites(func() error {
		if err := b.recordRebuildRelationExpansion("", RebuildRelationPass, "Terminal"); err != nil {
			return err
		}
		return b.recordRebuildRelationExpansion(fileToken, RebuildRelationPass, "")
	}))
	occupied, err := rebuildGuardHasPrefix(t.Context(), b.pending, rebuildHoldoutKey(rebuildClosureExpansionColumn, nil))
	require.NoError(t, err)
	require.False(t, occupied)
}

func TestRebuildRelationClosureSiteExpansionRefusesMalformedRows(t *testing.T) {
	from := rebuildClosureGroup(RebuildRelationPass, "pass-file:factory\x00caller.ts")[3:]
	to := rebuildClosureGroup(RebuildRelationName, "terminal")[3:]
	pair := append(rebuildHoldoutKey(rebuildClosureExpansionColumn, from), to...)
	propagated := rebuildHoldoutKey(rebuildClosurePropagatedColumn, from)
	propagated = propagated[:len(propagated):len(propagated)]
	for _, tc := range []struct {
		name, want string
		key, value []byte
		seed       bool
	}{
		{"short row", "invalid relation closure expansion row", pair[:len(pair)-1], nil, false},
		{"row value", "invalid relation closure expansion row", pair, []byte{1}, false},
		{"input kind", "invalid relation closure expansion kind", append(rebuildHoldoutKey(rebuildClosureExpansionColumn, append([]byte{0}, from[1:]...)), to...), nil, false},
		{"output kind", "invalid relation closure expansion kind", append(rebuildHoldoutKey(rebuildClosureExpansionColumn, from), append([]byte{0}, to[1:]...)...), nil, false},
		{"guard scope output", "invalid relation closure expansion kind", append(rebuildHoldoutKey(rebuildClosureExpansionColumn, from), rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope)[3:]...), nil, false},
		{"short seed", "invalid relation closure expansion seed", propagated, nil, true},
		{"empty seed", "invalid relation closure expansion seed", keyStrings(propagated, ""), nil, true},
		{"trailing seed", "invalid relation closure expansion seed", keyStrings(propagated, "python", "extra"), nil, true},
		{"seed value", "invalid relation closure expansion seed", keyStrings(propagated, "python"), []byte{1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			if tc.seed {
				require.NoError(t, b.pending.Set(pair, nil, pebble.NoSync))
			}
			require.NoError(t, b.pending.Set(tc.key, tc.value, pebble.NoSync))
			if tc.name == "guard scope output" {
				require.NoError(t, b.pending.Set(keyStrings(propagated, "python"), nil, pebble.NoSync))
			}
			err := b.withWrites(func() error {
				return b.expandRebuildRelationSites(t.Context())
			})
			require.ErrorContains(t, err, tc.want)
			occupied, seedErr := rebuildGuardHasPrefix(t.Context(), b.pending, append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0))
			require.NoError(t, seedErr)
			require.False(t, occupied)
			assertRebuildClosureRefused(t, b, err)
		})
	}
}

func TestRebuildRelationClosureGuardReexportPath(t *testing.T) {
	for _, tc := range []struct {
		name, heldKey string
		kind          graph.EdgeKind
		want          uint64
	}{
		{"selected re-export", "B", graph.EdgeReExports, 1},
		{"direct import", "B", graph.EdgeImports, 0},
		{"propagated path", "A", graph.EdgeReExports, 0},
		{"unrelated held path", "C", graph.EdgeReExports, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			ctx := t.Context()
			keep := func(string) (bool, error) { return true, nil }
			add := func(file, lang, name string, kind graph.EdgeKind) {
				t.Helper()
				n := &graph.Node{ID: file + "::" + name, FilePath: file, Name: name, Kind: graph.KindFunction, Language: lang}
				facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, EffectiveLanguage: lang, Nodes: []*graph.Node{n}}
				if kind != "" {
					facts.Edges = []*graph.Edge{{From: n.ID, To: "unresolved::import::B", Kind: kind, FilePath: file, Line: 1}}
				}
				if RebuildLinkedExtractor(lang) {
					require.NoError(t, b.AddParsedFileSelected("", facts, keep, true))
				} else {
					require.NoError(t, b.AddRebuildDeferredFile("", facts, keep))
				}
			}
			add("barrel.ts", "typescript", "Barrel", tc.kind)
			add("caller.ts", "typescript", "Caller", graph.EdgeCalls)
			add("terminal.go", "go", "Terminal", "")
			add("held.py", "python", "Held", graph.EdgeReExports)
			fileToken := RebuildRelationFileToken("factory", "caller.ts")
			var sites []string
			rules := RebuildRelationClosureRules{
				Node: func(n *graph.Node, held bool, emit RebuildRelationClosureEmit) error {
					if held {
						return emit(RebuildRelationPath, tc.heldKey)
					}
					if n.Name == "Terminal" {
						return emit(RebuildRelationPass, n.Name)
					}
					return nil
				},
				Edge: func(*graph.Edge, *graph.Node, *graph.Node, bool, RebuildRelationClosureEmit, RebuildRelationClosureSeed) error {
					return nil
				},
				GuardReexportPath: func(e *graph.Edge, mark func(string) error) error {
					sites = append(sites, e.FilePath)
					for _, key := range []string{"", "B", "B"} {
						if err := mark(key); err != nil {
							return err
						}
					}
					return nil
				},
				Bridge: func(e *graph.Edge, _, _ *graph.Node, bridge RebuildRelationClosureBridge) error {
					switch e.Kind {
					case graph.EdgeReExports:
						return bridge(RebuildRelationPath, "A", RebuildRelationPath, "B")
					case graph.EdgeImports:
						return bridge(RebuildRelationPath, "B", RebuildRelationGuardReexport, RebuildRelationGuardScope)
					case graph.EdgeCalls:
						return bridge(RebuildRelationGuardReexport, RebuildRelationGuardScope, RebuildRelationPass, fileToken)
					}
					return nil
				},
				SiteExpand: func(e *graph.Edge, _, _ *graph.Node, expand RebuildRelationClosureExpand) error {
					if e.Kind == graph.EdgeCalls {
						return expand(fileToken, RebuildRelationPass, "Terminal")
					}
					return nil
				},
			}
			stats, err := b.MarkRebuildRelationClosures(ctx, []string{"python"}, rules)
			require.NoError(t, err)
			if tc.kind == graph.EdgeReExports {
				require.Equal(t, []string{"barrel.ts"}, sites)
			} else {
				require.Empty(t, sites)
			}
			require.Equal(t, tc.want, stats.Pass)
			occupied, err := rebuildGuardHasPrefix(ctx, b.pending, rebuildHoldoutKey(rebuildClosureReexportColumn, nil))
			require.NoError(t, err)
			require.False(t, occupied)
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
			if tc.want != 0 {
				require.Equal(t, []RebuildIsolationAffectedScope{{FilePath: "terminal.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-scope", Count: 1}}, got)
			} else {
				require.Empty(t, got)
			}
		})
	}
}

func TestRebuildRelationClosureGuardReexportPathRefusesMalformedRows(t *testing.T) {
	group := rebuildClosureGroup(RebuildRelationPath, "B")[3:]
	marker := rebuildHoldoutKey(rebuildClosureReexportColumn, group)
	seed := append(rebuildHoldoutKey(rebuildClosureColumn, group), 0)
	seed = seed[:len(seed):len(seed)]
	for _, tc := range []struct {
		name, want string
		key, value []byte
		seed       bool
	}{
		{"short marker", "invalid relation guard re-export path row", marker[:len(marker)-1], nil, false},
		{"marker kind", "invalid relation guard re-export path row", rebuildHoldoutKey(rebuildClosureReexportColumn, rebuildClosureGroup(RebuildRelationName, "B")[3:]), nil, false},
		{"marker value", "invalid relation guard re-export path row", marker, []byte{1}, false},
		{"short seed", "invalid relation guard re-export path seed", seed, nil, true},
		{"empty seed", "invalid relation guard re-export path seed", keyStrings(seed, ""), nil, true},
		{"trailing seed", "invalid relation guard re-export path seed", keyStrings(seed, "python", "extra"), nil, true},
		{"seed value", "invalid relation guard re-export path seed", keyStrings(seed, "python"), []byte{1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			if tc.seed {
				require.NoError(t, b.pending.Set(marker, nil, pebble.NoSync))
			}
			require.NoError(t, b.pending.Set(tc.key, tc.value, pebble.NoSync))
			err := b.withWrites(func() error {
				return b.seedRebuildGuardReexportPaths(t.Context())
			})
			require.ErrorContains(t, err, tc.want)
			occupied, seedErr := rebuildGuardHasPrefix(t.Context(), b.pending, append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0))
			require.NoError(t, seedErr)
			require.False(t, occupied)
			assertRebuildClosureRefused(t, b, err)
		})
	}
}

func TestRebuildRelationClosureHeldImportCaller(t *testing.T) {
	for _, tc := range []struct {
		name, from, edgeFile string
		kind                 graph.EdgeKind
		fixture              any
		sameFile, missing    bool
		wantSeed             bool
	}{
		{name: "held file only", from: "held.vue", edgeFile: "held.vue"},
		{name: "held fixture only", from: "testdata/held.vue", edgeFile: "testdata/held.vue", fixture: true},
		{name: "held fixture live caller", from: "testdata/held.vue", edgeFile: "testdata/held.vue", fixture: true, sameFile: true, kind: graph.EdgeCalls, wantSeed: true},
		{name: "invalid fixture marker", from: "testdata/held.vue", edgeFile: "testdata/held.vue", fixture: "true", wantSeed: true},
		{name: "fixture at nonfixture path", from: "held.vue", edgeFile: "held.vue", fixture: true, wantSeed: true},
		{name: "retained caller", from: "caller.ts", edgeFile: "held.vue", wantSeed: true},
		{name: "unknown caller", from: "absent", edgeFile: "held.vue", wantSeed: true},
		{name: "other edge path", from: "held.vue", edgeFile: "other.vue", wantSeed: true},
		{name: "deferred receipt at another path", from: "x.vue", edgeFile: "x.vue", sameFile: true, kind: graph.EdgeCalls, wantSeed: true},
		{name: "same file call", from: "held.vue", edgeFile: "held.vue", sameFile: true, kind: graph.EdgeCalls, wantSeed: true},
		{name: "same file reference", from: "held.vue", edgeFile: "held.vue", sameFile: true, kind: graph.EdgeReferences, wantSeed: true},
		{name: "same file promoted read", from: "held.vue", edgeFile: "held.vue", sameFile: true, kind: graph.EdgeReads, wantSeed: true},
		{name: "missing source fallback", from: "held.vue", edgeFile: "held.vue", sameFile: true, missing: true, kind: graph.EdgeCalls, wantSeed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			ctx := t.Context()
			keep := func(string) (bool, error) { return true, nil }
			receipt := "held.vue"
			held := &graph.Node{ID: receipt, FilePath: receipt, Kind: graph.KindFile, Language: "vue"}
			if tc.fixture != nil {
				receipt = tc.from
				held.ID, held.FilePath, held.Kind = receipt, receipt, graph.KindFixture
				held.Meta = map[string]any{"fixture": tc.fixture}
			}
			if tc.from == "x.vue" {
				held.ID, held.FilePath = tc.from, tc.from
			}
			caller := &graph.Node{ID: "caller.ts", FilePath: "caller.ts", Kind: graph.KindFile, Language: "typescript"}
			terminal := &graph.Node{ID: "terminal.ts::Run", FilePath: "terminal.ts", Name: "Run", Kind: graph.KindMethod, Language: "typescript"}
			add := func(file string, nodes []*graph.Node, edges ...*graph.Edge) {
				t.Helper()
				require.NoError(t, b.AddParsedFileSelected("", ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}, EffectiveLanguage: "typescript", Nodes: nodes, Edges: edges}, keep, true))
			}
			add(caller.FilePath, []*graph.Node{caller}, &graph.Edge{From: caller.ID, To: "unresolved::Run", Kind: graph.EdgeCalls, FilePath: caller.FilePath})
			add(terminal.FilePath, []*graph.Node{terminal})
			if tc.sameFile {
				n := &graph.Node{ID: "cross.ts::Live", FilePath: held.FilePath, Kind: graph.KindFunction, Language: "typescript"}
				edge := &graph.Edge{From: n.ID, To: "unresolved::Run", FilePath: "cross.ts", Kind: tc.kind}
				if tc.missing {
					edge.FilePath = held.FilePath
					add("cross.ts", nil, edge)
				} else if held.FilePath != receipt {
					// The selected receipt classifies x.vue as linked. Its live
					// call cannot supply a deferred-caller marker for that path.
					edge.FilePath = held.FilePath
					add(held.FilePath, []*graph.Node{n}, edge)
				} else {
					add("cross.ts", []*graph.Node{n}, edge)
				}
			}
			imp := &graph.Edge{From: tc.from, To: "unresolved::import::./missing", FilePath: tc.edgeFile, Kind: graph.EdgeImports}
			require.NoError(t, b.AddRebuildDeferredFile("", ParseFacts{File: graph.FileMetaRow{FilePath: receipt, NodeCount: 1}, EffectiveLanguage: "vue", Nodes: []*graph.Node{held}, Edges: []*graph.Edge{imp}}, keep))
			rules := RebuildRelationClosureRules{
				Node: func(n *graph.Node, held bool, emit RebuildRelationClosureEmit) error {
					if !held && n.ID == terminal.ID {
						return emit(RebuildRelationGuardReexport, "Run")
					}
					return nil
				},
				Edge: func(e *graph.Edge, _, _ *graph.Node, held bool, emit RebuildRelationClosureEmit, _ RebuildRelationClosureSeed) error {
					if held && e.Kind == graph.EdgeImports {
						return emit(RebuildRelationGuardReexport, RebuildRelationGuardScope)
					}
					return nil
				},
				GuardEligible: func(e *graph.Edge, _ *graph.Node, mark func(string) error) error {
					if e.Kind == graph.EdgeCalls {
						return mark("Run")
					}
					return nil
				},
			}
			stats, err := b.MarkRebuildRelationClosures(ctx, []string{"vue"}, rules)
			require.NoError(t, err)
			if tc.wantSeed {
				require.EqualValues(t, 1, stats.GuardHeldImportsSeeded)
				require.Zero(t, stats.GuardHeldImportsExempted)
				require.EqualValues(t, 1, stats.GuardReexport)
			} else {
				require.EqualValues(t, 1, stats.GuardHeldImportsExempted)
				require.Zero(t, stats.GuardHeldImportsSeeded)
				require.Zero(t, stats.GuardReexport)
			}
			terminalPair := keyStrings(rebuildHoldoutKey(rebuildClosureResult, nil), terminal.FilePath, terminal.Language, "vue")
			labelled, err := rebuildGuardHasPrefix(ctx, b.pending, terminalPair)
			require.NoError(t, err)
			require.Equal(t, tc.wantSeed, labelled)
			occupied, err := rebuildGuardHasPrefix(ctx, b.pending, rebuildHoldoutKey(rebuildClosureImportColumn, nil))
			require.NoError(t, err)
			require.False(t, occupied)
		})
	}
}

func TestRebuildRelationClosureHeldImportRefusesMalformedRows(t *testing.T) {
	prefix := rebuildHoldoutKey(rebuildClosureImportColumn, nil)
	for _, tc := range []struct {
		name, want string
		key, value []byte
	}{
		{"bad caller key", "invalid relation guard import caller", prefix, nil},
		{"empty caller", "invalid relation guard import caller", keyStrings(prefix, ""), nil},
		{"caller value", "invalid relation guard import caller", keyStrings(prefix, "held.vue"), []byte{1}},
		{"bad edge key", "invalid relation guard import edge", append(keyStrings(prefix, "held.vue"), 'E'), nil},
		{"empty edge", "invalid relation guard import edge", keyStrings(prefix, "held.vue", ""), nil},
		{"missing language", "invalid relation guard import seed", keyStrings(prefix, "held.vue", "edge"), nil},
		{"empty language", "invalid relation guard import seed", keyStrings(prefix, "held.vue", "edge", ""), nil},
		{"trailing field", "invalid relation guard import seed", keyStrings(prefix, "held.vue", "edge", "vue", "other"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			require.NoError(t, b.pending.Set(tc.key, tc.value, pebble.NoSync))
			var stats RebuildRelationClosureStats
			err := b.withWrites(func() error { return b.seedRebuildGuardImports(t.Context(), &stats) })
			require.ErrorContains(t, err, tc.want)
			occupied, seedErr := rebuildGuardHasPrefix(t.Context(), b.pending, append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0))
			require.NoError(t, seedErr)
			require.False(t, occupied)
			assertRebuildClosureRefused(t, b, err)
		})
	}
}
