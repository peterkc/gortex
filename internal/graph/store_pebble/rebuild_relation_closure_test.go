package store_pebble

import (
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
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

func TestRebuildRelationClosuresLifecycleRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		col  byte
		want string
	}{
		{"occupied z", rebuildClosureColumn, "relation closure scratch occupied"},
		{"occupied Z", rebuildClosureResult, "relation closure scratch occupied"},
		{"occupied y", rebuildClosureBridgeColumn, "relation closure scratch occupied"},
		{"occupied Y", rebuildClosurePropagatedColumn, "relation closure scratch occupied"},
		{"occupied x", rebuildClosureExpansionColumn, "relation closure scratch occupied"},
		{"occupied X", rebuildClosureReexportColumn, "relation closure scratch occupied"},
		{"occupied I", rebuildClosureImportColumn, "relation closure scratch occupied"},
		{"after cut", 0, "relation closure after the private cut"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			ctx := t.Context()
			if tc.col != 0 {
				key := rebuildHoldoutKey(tc.col, nil)
				require.NoError(t, b.pending.Set(key, nil, pebble.NoSync))
			} else {
				require.NoError(t, b.IsolateRebuildLinks(ctx))
			}
			_, err := b.MarkRebuildRelationClosures(ctx, []string{"python"}, RebuildRelationClosureRules{})
			require.ErrorContains(t, err, tc.want)
			assertRebuildClosureRefused(t, b, err)
		})
	}
}

func TestRebuildRelationClosuresMalformedJoinRows(t *testing.T) {
	group := func(side byte) []byte { return append(rebuildClosureGroup(RebuildRelationName, "vote"), side) }
	for _, tc := range []struct {
		name string
		key  []byte
		seed bool
		want string
	}{
		{"short group", rebuildHoldoutKey(rebuildClosureColumn, []byte{byte(RebuildRelationName), 1}), false, "short relation closure row"},
		{"invalid side", keyStrings(group(2), "python"), false, "invalid relation closure side"},
		{"unterminated seed", group(0), false, "key terminator"},
		{"seed trailing field", keyStrings(group(0), "python", "extra"), false, "invalid relation closure seed key"},
		{"unterminated candidate", keyStrings(group(1), "a.ts"), true, "key terminator"},
		{"candidate trailing field", keyStrings(group(1), "a.ts", "typescript", "extra"), true, "invalid relation closure candidate key"},
		{"unseeded candidate trailing field", keyStrings(group(1), "a.ts", "typescript", "extra"), false, "invalid relation closure candidate key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			ctx := t.Context()
			if tc.seed {
				require.NoError(t, b.pending.Set(keyStrings(group(0), "python"), nil, pebble.NoSync))
			}
			require.NoError(t, b.pending.Set(tc.key, nil, pebble.NoSync))
			err := b.withWrites(func() error {
				count, err := b.applyRebuildRelationClosure(ctx, RebuildRelationName, nil)
				require.Zero(t, count)
				return err
			})
			require.ErrorContains(t, err, tc.want)
			occupied, guardErr := rebuildGuardHasPrefix(ctx, b.pending, rebuildHoldoutKey(rebuildClosureResult, nil))
			require.NoError(t, guardErr)
			require.False(t, occupied, "malformed input must not produce a join result")
			assertRebuildClosureRefused(t, b, err)
		})
	}
}

func TestRebuildRelationClosuresMalformedResultRows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields []string
		want   string
	}{
		{"short pair", []string{"a.ts", "typescript"}, "key terminator"},
		{"trailing field", []string{"a.ts", "typescript", "python", "extra"}, "invalid relation closure pair key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			key := keyStrings(rebuildHoldoutKey(rebuildClosureResult, nil), tc.fields...)
			require.NoError(t, b.pending.Set(key, nil, pebble.NoSync))
			err := b.FinishRebuildRelationClosures(t.Context())
			require.ErrorContains(t, err, tc.want)
			assertRebuildClosureRefused(t, b, err)
		})
	}
}

func assertRebuildClosureRefused(t *testing.T, b *BuildStore, want error) {
	t.Helper()
	for _, family := range []byte{'i', familyIsolation} {
		occupied, err := rebuildGuardHasPrefix(t.Context(), b.pending, []byte{family})
		require.NoError(t, err)
		require.False(t, occupied, "no private event or serving scope")
	}
	// A failed private quote poisons the writer before any relations table
	// can be sealed, even if the caller attempts to continue.
	tables, err := b.PrepareRelations(t.Context(), t.TempDir(), FileGraphBase{}, nil)
	require.ErrorIs(t, err, want)
	require.Empty(t, tables.Files)
	snap, err := b.OpenSnapshot()
	require.ErrorIs(t, err, ErrUnpublishedBuild)
	require.Nil(t, snap)
}

func TestRebuildRelationClosuresEdgeAttribution(t *testing.T) {
	b := newBuild(t, FullProfile)
	ctx := t.Context()
	keep := func(string) (bool, error) { return true, nil }
	add := func(file, language string, nodes []*graph.Node, edges ...*graph.Edge) {
		t.Helper()
		facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)}, EffectiveLanguage: language, Nodes: nodes, Edges: edges}
		if RebuildLinkedExtractor(language) {
			require.NoError(t, b.AddParsedFileSelected("", facts, keep, true))
		} else {
			require.NoError(t, b.AddRebuildDeferredFile("", facts, keep))
		}
	}
	node := func(file, name, language string) *graph.Node {
		return &graph.Node{ID: file + "::" + name, FilePath: file, Name: name, Kind: graph.KindFunction, Language: language}
	}
	from := node("from.ts", "From", "typescript")
	to := node("to.ts", "To", "typescript")
	held := node("held.py", "Held", "python")
	heldFile := &graph.Node{ID: "held.py", FilePath: "held.py", Name: "held.py", Kind: graph.KindFile, Language: "python"}
	for _, n := range []*graph.Node{from, to, node("receipt-hit.ts", "receipt", "typescript"), node("endpoint-hit.ts", "endpoint", "typescript"),
		node("defines-control.ts", string(graph.EdgeDefines), "typescript"), node("contains-control.ts", string(graph.EdgeContains), "typescript"), node("unrelated.ts", "unrelated", "typescript")} {
		add(n.FilePath, n.Language, []*graph.Node{n})
	}
	// The held receipt edge names only supported endpoints, so its 'e'
	// row is the only source of a held seed for the receipt token.
	add("held.py", "python", []*graph.Node{heldFile, held},
		&graph.Edge{From: from.ID, To: to.ID, FilePath: "held.py", Kind: graph.EdgeReferences},
		&graph.Edge{From: heldFile.ID, To: held.ID, FilePath: "held.py", Kind: graph.EdgeDefines},
		&graph.Edge{From: heldFile.ID, To: held.ID, FilePath: "held.py", Kind: graph.EdgeContains})
	// Neither the receipt owner nor its path is an endpoint. Only the 'p'
	// row can nominate owner.ts; the edge is not dropped by the cut.
	selected := &graph.Edge{From: from.ID, To: to.ID, FilePath: "shared.ts", Kind: graph.EdgeReferences}
	add("owner.ts", "typescript", nil, selected)
	add("later.ts", "typescript", nil, selected)
	// This selected receipt has no 'e' row. Only the target declaration's
	// 'l' row can seed an effect in endpoint-hit.ts, beyond raw cut scopes.
	add("endpoint-owner.ts", "typescript", nil, &graph.Edge{From: from.ID, To: held.ID, FilePath: "endpoint-owner.ts", Kind: graph.EdgeCalls})

	rules := RebuildRelationClosureRules{
		Node: func(n *graph.Node, held bool, emit RebuildRelationClosureEmit) error {
			if held {
				return nil
			}
			return emit(RebuildRelationName, n.Name)
		},
		Edge: func(e *graph.Edge, _, _ *graph.Node, _ bool, emit RebuildRelationClosureEmit, _ RebuildRelationClosureSeed) error {
			switch e.Kind {
			case graph.EdgeReferences:
				return emit(RebuildRelationName, "receipt")
			case graph.EdgeCalls:
				return emit(RebuildRelationName, "endpoint")
			case graph.EdgeDefines, graph.EdgeContains:
				return emit(RebuildRelationName, string(e.Kind))
			}
			return nil
		},
	}
	_, err := b.MarkRebuildRelationClosures(ctx, []string{"python"}, rules)
	require.NoError(t, err)
	require.Equal(t, []RebuildIsolationAffectedScope{
		{FilePath: "endpoint-hit.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "endpoint-owner.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-endpoint", Count: 1},
		{FilePath: "from.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-endpoint", Count: 2},
		{FilePath: "owner.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "receipt-hit.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "to.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-endpoint", Count: 1},
	}, sealRebuildClosureScopes(t, b, []string{"python"}))
}

func TestRebuildRelationClosuresShadowedReceiptAndCheckedSkip(t *testing.T) {
	b := newBuild(t, FullProfile)
	ctx := t.Context()
	keep := func(string) (bool, error) { return true, nil }
	winner := &graph.Node{ID: "shared::winner", FilePath: "winner.ts", Name: "winner", Kind: graph.KindFunction, Language: "typescript"}
	child := &graph.Node{ID: "shared::child", FilePath: "winner.ts", Name: "child", Kind: graph.KindFunction, Language: "typescript"}
	require.NoError(t, b.AddParsedFileSelected("", ParseFacts{
		File: graph.FileMetaRow{FilePath: "winner.ts", NodeCount: 2}, EffectiveLanguage: "typescript", Nodes: []*graph.Node{winner, child},
	}, keep, true))
	shadowWinner, shadowChild := *winner, *child
	shadowWinner.FilePath, shadowChild.FilePath = "shadow.py", "shadow.py"
	require.NoError(t, b.AddRebuildDeferredFile("", ParseFacts{
		File: graph.FileMetaRow{FilePath: "shadow.py", NodeCount: 2}, EffectiveLanguage: "python", Nodes: []*graph.Node{&shadowWinner, &shadowChild},
		Edges: []*graph.Edge{{From: winner.ID, To: child.ID, FilePath: "shadow.py", Kind: graph.EdgeDefines},
			{From: winner.ID, To: child.ID, FilePath: "shadow.py", Kind: graph.EdgeContains}},
	}, func(string) (bool, error) { return false, nil }))
	require.NoError(t, b.AddRebuildHeldSkip(&graph.Node{ID: "skip.java", FilePath: "skip.java", Name: "skip.java", Kind: graph.KindFile, Language: "java"}))
	for _, file := range []string{"chain.ts", "path.ts", "unrelated.ts"} {
		require.NoError(t, b.AddRebuildSelectedSkip(&graph.Node{ID: file, FilePath: file, Name: file, Kind: graph.KindFile, Language: "typescript"}))
	}
	rules := RebuildRelationClosureRules{
		Node: func(n *graph.Node, held bool, emit RebuildRelationClosureEmit) error {
			if held {
				return nil // the checked skip is seen, but has no matching key
			}
			switch n.FilePath {
			case "chain.ts":
				return emit(RebuildRelationPass, "link-chain")
			case "path.ts":
				return emit(RebuildRelationPath, "unproved-import-path")
			}
			return nil
		},
		Edge: func(*graph.Edge, *graph.Node, *graph.Node, bool, RebuildRelationClosureEmit, RebuildRelationClosureSeed) error {
			return nil
		},
	}
	_, err := b.MarkRebuildRelationClosures(ctx, []string{"java", "python"}, rules)
	require.NoError(t, err)
	require.Equal(t, []RebuildIsolationAffectedScope{
		{FilePath: "chain.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "path.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "winner.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-endpoint", Count: 2},
	}, sealRebuildClosureScopes(t, b, []string{"java", "python"}))
}

func sealRebuildClosureScopes(t *testing.T, b *BuildStore, deferred []string) []RebuildIsolationAffectedScope {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	require.NoError(t, b.CheckRebuildIsolationCoverage(deferred))
	coverage, err := b.prepareIsolationScopes(ctx)
	require.NoError(t, err)
	require.Equal(t, []RebuildIsolationDependency{{"typescript", "python"}}, coverage.IsolationDependencies)
	var scopes []RebuildIsolationAffectedScope
	require.NoError(t, pendingVisit(ctx, b.pending, []byte{familyIsolation}, func(r row) error {
		scope, err := decodeIsolationScope(r.key, r.value)
		if err == nil {
			scopes = append(scopes, scope)
		}
		return err
	}))
	return scopes
}
