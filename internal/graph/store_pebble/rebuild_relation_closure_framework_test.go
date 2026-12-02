package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildRelationClosuresProjectRawEdgesAndCensus(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	keep := func(string) (bool, error) { return true, nil }
	lose := func(string) (bool, error) { return false, nil }
	fileNode := func(file, language string) *graph.Node {
		return &graph.Node{ID: file, FilePath: file, Name: file, Kind: graph.KindFile, Language: language}
	}
	facts := func(file, language string, nodes []*graph.Node, edges ...*graph.Edge) ParseFacts {
		return ParseFacts{
			File:              graph.FileMetaRow{FilePath: file, NodeCount: len(nodes)},
			EffectiveLanguage: language,
			Nodes:             nodes,
			Edges:             edges,
		}
	}

	// owner.ts records a reference at another file's site. Only the first
	// receipt attribution can add owner.ts to that edge's cohort.
	owned := &graph.Edge{From: "caller.ts", To: "target.ts", Kind: graph.EdgeReferences, FilePath: "caller.ts", Line: 2,
		Meta: map[string]any{"cohort": "receipt-vote"}}
	endpoint := &graph.Edge{From: "caller.ts", To: "held.java::run", Kind: graph.EdgeReferences, FilePath: "caller.ts", Line: 3,
		Meta: map[string]any{"cohort": "endpoint-vote"}}
	receipt := &graph.Edge{From: "caller.ts", To: "unresolved::run", Kind: graph.EdgeReferences, FilePath: "caller.ts", Line: 4,
		Meta: map[string]any{"cohort": "receipt-vote"}}
	duplicate := *receipt
	duplicate.Meta = map[string]any{"cohort": "losing-payload"}
	shared := &graph.Node{ID: "pkg::shared", Name: "shared", Kind: graph.KindPackage, FilePath: "caller.ts", Language: "typescript"}
	callerNodes := []*graph.Node{fileNode("caller.ts", "typescript"), shared}
	require.NoError(t, b.AddParsedFileSelected("", facts("caller.ts", "typescript", callerNodes, endpoint), keep, true))
	method := &graph.Node{ID: endpoint.To, FilePath: "held.java", Name: "run", Kind: graph.KindMethod, Language: "java"}
	heldNodes := []*graph.Node{fileNode("held.java", "java"), method}
	defines := &graph.Edge{From: "held.java", To: method.ID, Kind: graph.EdgeDefines, FilePath: "held.java"}
	contains := &graph.Edge{From: "held.java", To: method.ID, Kind: graph.EdgeContains, FilePath: "held.java"}
	require.NoError(t, b.AddRebuildDeferredFile("", facts("held.java", "java", heldNodes, defines, contains), keep))
	// Python loses all node claims, but its first raw edge is still evidence.
	require.NoError(t, b.AddRebuildDeferredFile("", facts("held.py", "python", []*graph.Node{shared}, receipt), lose))
	require.NoError(t, b.AddParsedFileSelected("", facts("owner.ts", "typescript", []*graph.Node{fileNode("owner.ts", "typescript")}, owned, &duplicate), keep, true))
	// Ruby loses all node claims and has no edges, so only the census can seed it.
	require.NoError(t, b.AddRebuildDeferredFile("", facts("shadow.rb", "ruby", []*graph.Node{shared}), lose))
	for _, file := range []string{"chain.ts", "target.ts", "unrelated.ts", "vote.ts"} {
		require.NoError(t, b.AddParsedFileSelected("", facts(file, "typescript", []*graph.Node{fileNode(file, "typescript")}), keep, true))
	}

	rules := RebuildRelationClosureRules{
		Node: func(n *graph.Node, held bool, emit RebuildRelationClosureEmit) error {
			if held {
				return nil
			}
			switch n.ID {
			case "chain.ts":
				return emit(RebuildRelationPass, "link-chain")
			case "vote.ts":
				if err := emit(RebuildRelationName, "endpoint-vote"); err != nil {
					return err
				}
				return emit(RebuildRelationPath, "unproved-import-path")
			}
			return nil
		},
		Edge: func(e *graph.Edge, _, _ *graph.Node, held bool, emit RebuildRelationClosureEmit, _ RebuildRelationClosureSeed) error {
			if e.Kind == graph.EdgeDefines || e.Kind == graph.EdgeContains {
				t.Errorf("projected structural edge %s", e.Kind)
				return nil
			}
			if !held && e.To != owned.To {
				return nil
			}
			token, _ := e.Meta["cohort"].(string)
			return emit(RebuildRelationName, token)
		},
	}
	deferred := []string{"java", "python", "ruby"}
	_, err := b.MarkRebuildRelationClosures(ctx, deferred, rules)
	require.NoError(t, err)
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	require.NoError(t, b.FinishRebuildRelationClosures(ctx))
	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	live, err := b.pendingEdge(pendingEdgeKey(owned))
	require.NoError(t, err)
	require.Equal(t, owned, live)
	require.NoError(t, b.CheckRebuildIsolationCoverage(deferred))
	_, err = b.prepareIsolationScopes(ctx)
	require.NoError(t, err)
	var scopes []RebuildIsolationAffectedScope
	require.NoError(t, pendingVisit(ctx, b.pending, []byte{familyIsolation}, func(r row) error {
		scope, err := decodeIsolationScope(r.key, r.value)
		if err == nil {
			scopes = append(scopes, scope)
		}
		return err
	}))
	require.Equal(t, []RebuildIsolationAffectedScope{
		{FilePath: "caller.ts", SupportedLanguage: "typescript", DeferredLanguage: "java", Cause: "held-endpoint", Count: 1},
		{FilePath: "caller.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-endpoint", Count: 1},
		{FilePath: "chain.ts", SupportedLanguage: "typescript", DeferredLanguage: "ruby", Cause: "held-scope", Count: 1},
		{FilePath: "owner.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "target.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "vote.ts", SupportedLanguage: "typescript", DeferredLanguage: "java", Cause: "held-scope", Count: 1},
		{FilePath: "vote.ts", SupportedLanguage: "typescript", DeferredLanguage: "ruby", Cause: "held-scope", Count: 1},
	}, scopes)
}

func TestRebuildRelationClosuresRefuseOccupiedScratch(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{"cohort", appendKeyString(append(rebuildClosureGroup(RebuildRelationName, "token"), 0), "python")},
		{"result", keyStrings(rebuildHoldoutKey(rebuildClosureResult, nil), "owner.ts", "typescript", "python")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			b := newBuild(t, FullProfile)
			require.NoError(t, b.pending.Set(tc.key, nil, pebble.NoSync))
			_, err := b.MarkRebuildRelationClosures(ctx, []string{"python"}, RebuildRelationClosureRules{})
			require.ErrorIs(t, err, errInvalidRecord)
			require.ErrorContains(t, err, "relation closure scratch occupied")
			found, err := rebuildGuardHasPrefix(ctx, b.pending, tc.key)
			require.NoError(t, err)
			require.True(t, found)
		})
	}
}

func TestRebuildRelationClosuresRefuseAfterCut(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	require.NoError(t, b.IsolateRebuildLinks(ctx))
	_, err := b.MarkRebuildRelationClosures(ctx, []string{"python"}, RebuildRelationClosureRules{})
	require.ErrorIs(t, err, errInvalidRecord)
}

// Normal writers cannot produce either malformed cohort key. Inject one per
// store to exercise the private decoder without tripping the occupied guard.
func TestRebuildRelationClosuresRefuseMalformedCohort(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  []byte
		want string
	}{
		{"missing side", rebuildClosureGroup(RebuildRelationName, "token"), "short relation closure row"},
		{"unknown side", keyStrings(append(rebuildClosureGroup(RebuildRelationName, "token"), 2), "owner.ts", "typescript"), "invalid relation closure side"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			require.NoError(t, b.pending.Set(tc.key, nil, pebble.NoSync))
			_, err := b.applyRebuildRelationClosure(t.Context(), RebuildRelationName, nil)
			require.ErrorIs(t, err, errInvalidRecord)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestRebuildRelationClosuresRefuseMalformedPair(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	key := keyStrings(rebuildHoldoutKey(rebuildClosureResult, nil), "owner.ts", "typescript", "python")
	require.NoError(t, b.pending.Set(append(key, 'x'), nil, pebble.NoSync))
	err := b.FinishRebuildRelationClosures(ctx)
	require.ErrorIs(t, err, errInvalidRecord)
	require.ErrorContains(t, err, "invalid relation closure pair key")
	marked, err := rebuildGuardHasPrefix(ctx, b.pending, []byte{'i'})
	require.NoError(t, err)
	require.False(t, marked)
}
